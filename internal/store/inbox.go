package store

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// InboxLatest is the After value that asks for the end of the inbox only.
const InboxLatest = "latest"

const (
	// inboxMaxItems and inboxMaxAge bound the inbox: older items are
	// dropped, and a cursor that still points before them reads a gap.
	inboxMaxItems = 1000
	inboxMaxAge   = 30 * 24 * time.Hour
)

// ErrInboxUnavailable means the inbox file has not been read: the engine
// has not opened it, or reading it failed.
var ErrInboxUnavailable = errors.New("notification inbox unavailable")

// ErrInboxCursor means a cursor that Inbox.Page did not give.
var ErrInboxCursor = errors.New("not a cursor of the notification inbox")

// InboxItem is one notification as get_notifications returns it. It holds
// fixed fields only, no message text. Append sets ID and Time.
type InboxItem struct {
	ID                string    `json:"id"`
	Time              time.Time `json:"time"`
	Type              string    `json:"type"`
	Scope             string    `json:"scope"`
	Provider          string    `json:"provider"`
	Group             string    `json:"group,omitempty"`
	Account           string    `json:"account,omitempty"`
	Window            string    `json:"window,omitempty"`
	AvailableAccounts *int      `json:"available_accounts,omitempty"`
	TotalAccounts     int       `json:"total_accounts,omitempty"`
	RemainingPercent  *float64  `json:"remaining_percent,omitempty"`
	ResetAt           string    `json:"reset_at,omitempty"`
	// RecoveryEstimate is only in an item of type exhausted.
	RecoveryEstimate *RecoveryEstimate `json:"recovery_estimate,omitempty"`
	Source           string            `json:"source,omitempty"`
	Models           []string          `json:"models,omitempty"`
	Confidence       *float64          `json:"confidence,omitempty"`
}

// InboxQuery selects a page. After and Since exclude each other; without
// both, the page is the newest Limit items.
type InboxQuery struct {
	// After is a cursor of an earlier page, whose items are left out, or
	// InboxLatest.
	After string
	// Since starts the page at the first item of that second or later.
	Since time.Time
	Limit int
}

// InboxPage is the answer to an InboxQuery, oldest item first.
type InboxPage struct {
	Enabled       bool        `json:"enabled"`
	Notifications []InboxItem `json:"notifications"`
	// Cursor is the position after the last item of the page.
	Cursor  string `json:"cursor"`
	HasMore bool   `json:"has_more"`
	// Gap is set when items the query asks for are no longer kept.
	Gap bool `json:"gap"`
}

// inboxFile is the content of the inbox file. The item at index i has
// position Dropped+1+i in the stream; positions are never used again.
type inboxFile struct {
	// Stream tells this inbox from one that was lost and made anew, whose
	// positions start over.
	Stream  string `json:"stream"`
	Dropped int64  `json:"dropped"`
	// DroppedAt is the time of the last dropped item.
	DroppedAt time.Time   `json:"dropped_at,omitzero"`
	Items     []InboxItem `json:"items"`
}

// Inbox keeps the notifications that MCP clients pull. Reading takes
// nothing out of it: each client holds its own cursor. It is off until
// SetEnabled turns it on. While it is off it takes and gives no items, and
// turning it off drops the ones it holds.
type Inbox struct {
	mu      sync.Mutex
	path    string
	enabled bool
	// drop is set when the inbox was turned off before the file was read:
	// the items of the file are then dropped as well.
	drop   bool
	loaded bool
	onDisk bool // the file exists
	dirty  bool // file differs from the one on disk
	file   inboxFile
}

// Open sets the file of the inbox and reads it. A missing file is an empty
// inbox. One that does not parse is renamed aside, as StateFile.Load does
// with state.json, and the inbox starts anew with an error wrapping
// ErrStateCorrupt. After any other error Append and Flush read it again.
func (b *Inbox) Open(path string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loaded && b.path == path {
		return nil
	}
	b.path, b.loaded = path, false
	return b.loadLocked(now)
}

func (b *Inbox) loadLocked(now time.Time) error {
	if b.loaded {
		return nil
	}
	if b.path == "" {
		return ErrInboxUnavailable
	}
	raw, err := os.ReadFile(b.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %w", ErrInboxUnavailable, err)
	}
	var file inboxFile
	var corrupt error
	onDisk := err == nil
	if onDisk {
		parseErr := json.Unmarshal(raw, &file)
		if parseErr == nil && (file.Stream == "" || file.Dropped < 0) {
			parseErr = errors.New("missing stream")
		}
		if parseErr != nil {
			backup := b.path + ".corrupt-" + now.Format("20060102-150405")
			if err := renameFile(b.path, backup); err != nil {
				return fmt.Errorf("%w: %v: %w", ErrInboxUnavailable, parseErr, err)
			}
			corrupt = fmt.Errorf("%w: moved to %s: %w", ErrStateCorrupt, backup, parseErr)
			// What the lost file held is a gap for every earlier since.
			file, onDisk = inboxFile{DroppedAt: now.UTC().Truncate(time.Second)}, false
		}
	}
	if file.Stream == "" {
		file.Stream = randomID(8)
	}
	b.file, b.loaded, b.onDisk = file, true, onDisk
	b.dirty = b.enabled && !onDisk
	if b.drop || !b.enabled {
		b.dropLocked(len(b.file.Items))
	}
	b.drop = false
	b.pruneLocked(now)
	return errors.Join(corrupt, b.flushLocked())
}

// SetEnabled turns the inbox on or off; off drops its items at once. An
// error means that the change is not on disk yet; Flush tries again.
func (b *Inbox) SetEnabled(on bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.enabled = on
	if !b.loaded {
		b.drop = b.drop || !on
		return nil
	}
	if !on {
		b.dropLocked(len(b.file.Items))
	} else if !b.onDisk {
		// The stream of the cursors given from now on.
		b.dirty = true
	}
	return b.flushLocked()
}

// Flush writes what is not on disk yet, and reads the file when Open could
// not.
func (b *Inbox) Flush(now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.path == "" {
		return nil
	}
	if err := b.loadLocked(now); err != nil {
		return err
	}
	return b.flushLocked()
}

func (b *Inbox) flushLocked() error {
	if !b.dirty {
		return nil
	}
	raw, err := json.MarshalIndent(b.file, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(b.path, ".notifications-*.json", raw); err != nil {
		return err
	}
	b.dirty, b.onDisk = false, true
	return nil
}

// dropLocked drops the n oldest items.
func (b *Inbox) dropLocked(n int) {
	if n <= 0 {
		return
	}
	b.file.Dropped += int64(n)
	b.file.DroppedAt = b.file.Items[n-1].Time
	b.file.Items = slices.Clone(b.file.Items[n:])
	b.dirty = true
}

func (b *Inbox) pruneLocked(now time.Time) {
	n := max(0, len(b.file.Items)-inboxMaxItems)
	for n < len(b.file.Items) && now.Sub(b.file.Items[n].Time) > inboxMaxAge {
		n++
	}
	b.dropLocked(n)
}

// Append adds items at now and writes the file before it returns. On an
// error none of them is added, so the caller can hand them over again. It
// drops them without an error while the inbox is off.
//
// Every item is added as a notification of its own, also one equal to an
// earlier item: two recoveries of a window minutes apart can read the same.
// A caller that retries a push does not hand over the items that are in the
// inbox already (Delivery Queued).
func (b *Inbox) Append(items []InboxItem, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.enabled || len(items) == 0 {
		return nil
	}
	if err := b.loadLocked(now); err != nil && !errors.Is(err, ErrStateCorrupt) {
		return err
	}
	before, wasDirty := b.file, b.dirty
	for _, item := range items {
		item.ID, item.Time = randomID(12), now.UTC().Truncate(time.Second)
		b.file.Items = append(slices.Clip(b.file.Items), item)
		b.dirty = true
	}
	b.pruneLocked(now)
	if err := b.flushLocked(); err != nil {
		b.file, b.dirty = before, wasDirty
		return err
	}
	return nil
}

// Page reads the items q selects. It writes nothing.
func (b *Inbox) Page(q InboxQuery, now time.Time) (InboxPage, error) {
	var stream string
	var position int64
	if q.After != "" && q.After != InboxLatest {
		var ok bool
		if stream, position, ok = parseCursor(q.After); !ok {
			return InboxPage{}, ErrInboxCursor
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loaded {
		return InboxPage{}, ErrInboxUnavailable
	}
	b.pruneLocked(now)
	items, dropped := b.file.Items, b.file.Dropped
	page := InboxPage{Enabled: b.enabled, Notifications: []InboxItem{}}
	start := len(items)
	switch {
	case !b.enabled || q.After == InboxLatest:
	case q.After != "":
		// A position past the end is one of a file restored from a copy.
		if stream != b.file.Stream || position < dropped || position > dropped+int64(len(items)) {
			page.Gap, start = true, 0
		} else {
			start = int(position - dropped)
		}
	case !q.Since.IsZero():
		since := q.Since.UTC().Truncate(time.Second)
		page.Gap = !b.file.DroppedAt.IsZero() && !b.file.DroppedAt.Before(since)
		if i := slices.IndexFunc(items, func(item InboxItem) bool { return !item.Time.Before(since) }); i >= 0 {
			start = i
		}
	default:
		start = max(0, len(items)-q.Limit)
	}
	end := min(len(items), start+q.Limit)
	page.Notifications = append(page.Notifications, items[start:end]...)
	page.Cursor, page.HasMore = cursorAt(b.file.Stream, dropped+int64(end)), end < len(items)
	return page, nil
}

func cursorAt(stream string, position int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(stream + "." + strconv.FormatInt(position, 10)))
}

func parseCursor(cursor string) (stream string, position int64, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", 0, false
	}
	stream, digits, ok := strings.Cut(string(raw), ".")
	position, err = strconv.ParseInt(digits, 10, 64)
	return stream, position, ok && stream != "" && err == nil && position >= 0
}

func randomID(n int) string {
	raw := make([]byte, n)
	rand.Read(raw) // never fails; see crypto/rand.Read
	return hex.EncodeToString(raw)
}
