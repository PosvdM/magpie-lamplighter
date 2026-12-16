package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// redirectServers returns a server that redirects /away to another host and
// /here to /ok on itself, and reports whether the other host got a request.
func redirectServers(t *testing.T, ok string) (*httptest.Server, *bool) {
	t.Helper()
	reached := new(bool)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*reached = true
		w.Write([]byte(ok))
	}))
	t.Cleanup(other.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/away"):
			http.Redirect(w, r, other.URL+"/x", http.StatusTemporaryRedirect)
		case strings.HasPrefix(r.URL.Path, "/here"):
			http.Redirect(w, r, "/ok", http.StatusTemporaryRedirect)
		default:
			w.Write([]byte(ok))
		}
	}))
	t.Cleanup(server.Close)
	return server, reached
}

// Webhook and Bark do not follow a redirect to another host, which would
// take the custom headers along; the engine's client is used as given
// otherwise. A redirect on the same host is followed.
func TestNotifyRejectsRedirectToAnotherHost(t *testing.T) {
	client := &http.Client{Timeout: 5 * time.Second}
	server, reached := redirectServers(t, `{"code":200}`)
	w, err := webhookFromYAML(t, "webhook:\n  url: "+server.URL+"/away\n  headers:\n    X-Api-Key: k-123456789\n")
	if err != nil {
		t.Fatal(err)
	}
	w.Client = client
	if _, err := w.Deliver(context.Background(), testMessage); err == nil || *reached {
		t.Fatalf("webhook: err %v, other host reached %v", err, *reached)
	}
	b := &Bark{URL: server.URL + "/away/devicekey", Client: client}
	if err := b.Send(context.Background(), testMessage); err == nil || *reached || strings.Contains(err.Error(), "devicekey") {
		t.Fatalf("bark: err %v, other host reached %v", err, *reached)
	}
	w, _ = webhookFromYAML(t, "webhook:\n  url: "+server.URL+"/here\n")
	w.Client = client
	if _, err := w.Deliver(context.Background(), testMessage); err != nil {
		t.Fatalf("webhook same host: %v", err)
	}
	b = &Bark{URL: server.URL + "/here/devicekey", Client: client}
	if err := b.Send(context.Background(), testMessage); err != nil {
		t.Fatalf("bark same host: %v", err)
	}
	if client.CheckRedirect != nil {
		t.Fatal("the caller's client changed")
	}
}
