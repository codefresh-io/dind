package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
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

func TestReplayReturnsStoredEventsOfEveryType(t *testing.T) {
	since := time.Unix(1700000000, 0)
	until := time.Unix(1700000100, 500)
	var query url.Values
	c := newTestClient(t, 5*time.Second, func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"Type":"network","Action":"create","Actor":{"ID":"n1"},"timeNano":1700000001000000000}` + "\n" +
			`{"Type":"volume","Action":"mount","Actor":{"ID":"v1"},"timeNano":1700000002000000000}` + "\n"))
	})

	got, err := c.Replay(context.Background(), since, until)
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	want := []Event{
		{Type: "network", Action: "create", ID: "n1", Time: time.Unix(1700000001, 0)},
		{Type: "volume", Action: "mount", ID: "v1", Time: time.Unix(1700000002, 0)},
	}
	if len(got) != len(want) {
		t.Fatalf("Replay = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Type != want[i].Type || got[i].Action != want[i].Action || got[i].ID != want[i].ID || !got[i].Time.Equal(want[i].Time) {
			t.Errorf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if query.Get("since") != "1700000000.000000000" || query.Get("until") != "1700000100.000000500" {
		t.Errorf("query since=%q until=%q, want 1700000000.000000000 and 1700000100.000000500", query.Get("since"), query.Get("until"))
	}
	if f := query.Get("filters"); f != "" {
		t.Errorf("query filters = %q, want none", f)
	}
}

func TestReplayAppliesTimeout(t *testing.T) {
	c := newTestClient(t, 50*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	start := time.Now()
	if _, err := c.Replay(context.Background(), time.Unix(1, 0), time.Unix(2, 0)); err == nil {
		t.Error("Replay of a stream that never ends returned no error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Replay returned after %s, want under 2s", elapsed)
	}
}

func TestEventsEndWithoutErrorWhenDockerClosesTheStream(t *testing.T) {
	c := newTestClient(t, 5*time.Second, func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("filters"); !strings.Contains(got, "container") {
			t.Errorf("query filters = %q, want the type filter", got)
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"Type":"container","Action":"start","Actor":{"ID":"c1","Attributes":{"image":"alpine"}},"timeNano":5}` + "\n"))
	})

	var got []Event
	for event, err := range c.Events(context.Background(), time.Unix(1, 0), "container", "image") {
		if err != nil {
			t.Fatalf("the sequence yielded %v, want it to end without an error", err)
		}
		got = append(got, event)
	}
	if len(got) != 1 || got[0].ID != "c1" || got[0].Image != "alpine" {
		t.Errorf("events = %+v, want the start of c1 with image alpine", got)
	}
}

func TestEventsYieldTheErrorThatBreaksTheStream(t *testing.T) {
	c := newTestClient(t, 5*time.Second, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"Type":"volume","Action":"mount","Actor":{"ID":"v1"},"timeNano":5}` + "\n" + `{"Type":`))
	})

	var got []Event
	var failures []error
	for event, err := range c.Events(context.Background(), time.Unix(1, 0), "volume") {
		if err != nil {
			failures = append(failures, err)
			continue
		}
		got = append(got, event)
	}
	if len(got) != 1 || got[0].ID != "v1" {
		t.Errorf("events = %+v, want the mount of v1", got)
	}
	if len(failures) != 1 {
		t.Errorf("errors = %v, want exactly one, after which the sequence ends", failures)
	}
}

func TestEventsStopTheRequestWhenTheCallerStopsRanging(t *testing.T) {
	requestEnded := make(chan struct{})
	c := newTestClient(t, 5*time.Second, func(w http.ResponseWriter, r *http.Request) {
		defer close(requestEnded)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = w.Write([]byte(`{"Type":"volume","Action":"mount","Actor":{"ID":"v1"},"timeNano":5}` + "\n"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	for range c.Events(context.Background(), time.Unix(1, 0), "volume") {
		break
	}
	select {
	case <-requestEnded:
	case <-time.After(2 * time.Second):
		t.Error("the events request is still open after the caller stopped ranging")
	}
}
