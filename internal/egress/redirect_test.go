package egress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/PosvdM/magpie-lamplighter/internal/quota"
)

// A redirect to another host is not followed: its response is returned, and
// the account header does not reach the other host. A redirect on the same
// host is followed.
func TestRedirects(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Chatgpt-Account-Id") != ""
		w.Write([]byte("other"))
	}))
	defer other.Close()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/away":
			http.Redirect(w, r, other.URL+"/x", http.StatusFound)
		case "/here":
			http.Redirect(w, r, "/usage", http.StatusFound)
		default:
			w.Write([]byte("usage"))
		}
	}))
	defer server.Close()
	header := http.Header{"Chatgpt-Account-Id": {"acc"}}
	resp, err := (&Egress{}).Do(context.Background(), "direct", quota.Request{Method: "GET", URL: server.URL + "/away", Header: header})
	if err != nil || resp.Status != http.StatusFound || leaked {
		t.Fatalf("away: status %d, leaked %v, err %v", resp.Status, leaked, err)
	}
	resp, err = (&Egress{}).Do(context.Background(), "direct", quota.Request{Method: "GET", URL: server.URL + "/here", Header: header})
	if err != nil || resp.Status != 200 || string(resp.Body) != "usage" {
		t.Fatalf("here: %+v, %v", resp, err)
	}
}
