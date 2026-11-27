package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

func newTestClient(t *testing.T, timeout time.Duration, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/_ping") {
			w.Header().Set("Api-Version", "1.52")
			w.WriteHeader(http.StatusOK)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(timeout, client.WithHost("tcp://"+srv.Listener.Addr().String()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestClientAppliesTimeout(t *testing.T) {
	c := newTestClient(t, 50*time.Millisecond, func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})

	start := time.Now()
	_, err := c.Snapshot(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Snapshot error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Snapshot returned after %s, want under 2s", elapsed)
	}
}

func TestIsNotFound(t *testing.T) {
	c := newTestClient(t, 5*time.Second, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: gone"}`))
	})

	_, err := c.ContainerImage(context.Background(), "gone")
	if err == nil {
		t.Fatal("ContainerImage of a missing container returned no error")
	}
	if !IsNotFound(err) {
		t.Errorf("IsNotFound(%v) = false, want true", err)
	}
	if IsNotFound(context.DeadlineExceeded) {
		t.Error("IsNotFound(context.DeadlineExceeded) = true, want false")
	}
}
