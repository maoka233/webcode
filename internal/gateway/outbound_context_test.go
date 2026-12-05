package gateway

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestOutboundMCPContextBoundary(t *testing.T) {
	type inboundKey struct{}
	parent, cancel := context.WithTimeout(context.WithValue(context.Background(), inboundKey{}, "inbound-only"), time.Minute)
	defer cancel()
	parent = context.WithValue(parent, outboundTraceKey{}, "0123456789abcdef0123456789abcdef")
	out := outboundMCPContext(parent)
	if out.Value(inboundKey{}) != nil {
		t.Fatal("inbound context value escaped role boundary")
	}
	if gatewayRequestID(out) != gatewayRequestID(parent) {
		t.Fatal("request ID was lost")
	}
	if parent.Value(inboundKey{}) != "inbound-only" {
		t.Fatal("parent was mutated")
	}
	if out.Done() != parent.Done() {
		t.Fatal("cancellation channel was detached")
	}
	d1, ok1 := parent.Deadline()
	d2, ok2 := out.Deadline()
	if ok1 != ok2 || !d1.Equal(d2) {
		t.Fatal("deadline changed")
	}
	child, stop := context.WithTimeout(out, time.Hour)
	defer stop()
	cancel()
	select {
	case <-child.Done():
	case <-time.After(time.Second):
		t.Fatal("child did not inherit cancellation")
	}
	if !errors.Is(out.Err(), context.Canceled) {
		t.Fatal("cancellation error lost")
	}
}

func TestOutboundMCPContextDeadline(t *testing.T) {
	parent, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	out := outboundMCPContext(parent)
	select {
	case <-out.Done():
	case <-time.After(time.Second):
		t.Fatal("deadline detached")
	}
	if !errors.Is(out.Err(), context.DeadlineExceeded) {
		t.Fatal("deadline error lost")
	}
}
