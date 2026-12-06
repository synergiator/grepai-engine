package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProxyAndMetrics(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(201); _, _ = io.WriteString(w, r.URL.Path) }))
	defer upstream.Close()
	g, err := newGateway(upstream.URL, 6000, 1, 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(g)
	defer s.Close()
	resp, err := http.Post(s.URL+"/api/embed", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || string(b) != "/api/embed" {
		t.Fatalf("unexpected %v %s", resp.Status, b)
	}
	resp2, err := http.Get(s.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	b, _ = io.ReadAll(resp2.Body)
	if !strings.Contains(string(b), "grepai_gateway_requests_total 1") {
		t.Fatal(string(b))
	}
}
func TestBoundedQueue(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-release }))
	defer upstream.Close()
	g, _ := newGateway(upstream.URL, 6000, 1, 0, time.Second)
	s := httptest.NewServer(g)
	defer s.Close()
	done := make(chan struct{})
	go func() {
		r, e := http.Post(s.URL+"/api/embed", "text/plain", nil)
		if e == nil {
			r.Body.Close()
		}
		close(done)
	}()
	<-entered
	r, err := http.Post(s.URL+"/api/embed", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 503 {
		t.Fatalf("expected 503, got %d", r.StatusCode)
	}
	close(release)
	<-done
}
func TestRateAndTimeout(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	g, _ := newGateway(upstream.URL, 60, 1, 2, 60*time.Millisecond)
	s := httptest.NewServer(g)
	defer s.Close()
	r, e := http.Post(s.URL+"/api/embed", "text/plain", nil)
	if e != nil {
		t.Fatal(e)
	}
	r.Body.Close()
	r, e = http.Post(s.URL+"/api/embeddings", "text/plain", nil)
	if e != nil {
		t.Fatal(e)
	}
	r.Body.Close()
	if r.StatusCode != 503 {
		t.Fatalf("expected timeout, got %d", r.StatusCode)
	}
}
func TestInvalidConfig(t *testing.T) {
	if _, err := newGateway("invalid", 0, 0, 0, time.Second); err == nil {
		t.Fatal("expected error")
	}
}
