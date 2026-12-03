package main

import (
	"context"
	"testing"
	"time"
)

func TestWebServerStartupAndGracefulShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- run(ctx, "127.0.0.1:0", "", "all", true, time.Second, 1000) }()
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not shut down")
	}
}
func TestInvalidWebConfiguration(t *testing.T) {
	for _, item := range []struct {
		mode    string
		timeout time.Duration
		rows    int
	}{{"invalid", time.Second, 1}, {"all", 0, 1}, {"all", time.Second, 0}} {
		if err := run(context.Background(), "127.0.0.1:0", "", item.mode, false, item.timeout, item.rows); err == nil {
			t.Fatal("invalid configuration accepted")
		}
	}
}
