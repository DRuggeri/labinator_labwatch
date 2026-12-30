package powerman

import (
	"context"
	"testing"
	"time"
)

func TestWatchSendsInitialAllOffStatus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	statuses := make(chan PowerStatus, 1)
	manager := &PowerManager{}
	go manager.Watch(ctx, statuses)
	select {
	case status := <-statuses:
		if status != (PowerStatus{}) {
			t.Fatalf("unexpected initial status: %+v", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("initial power status not delivered")
	}
}
