package deepai

import (
	"testing"
	"time"
)

// TestRuntimeSourceOverridesInstance locks in the "pull over push" priority.
//
// Background: lane and check-in budget are both adjustable at runtime from the console. Previously Server had to "push" new values
// to direct and every proxy client (plus once more when creating a client),
// and missing one showed up as "proxied accounts behave differently from direct ones". After changing to fetch per request,
// a source change takes effect immediately.
func TestRuntimeSourceOverridesInstance(t *testing.T) {
	c := &Client{}

	// No Runtime, no instance value: use the compile-time lane.
	if got := c.laneVersion(); got != LaneVersion {
		t.Fatalf("laneVersion = %q, want compile-time %q", got, LaneVersion)
	}
	// Instance value (push) in place.
	c.SetLane("5")
	if got := c.laneVersion(); got != "5" {
		t.Fatalf("laneVersion after SetLane = %q, want 5", got)
	}

	// Runtime has higher priority and is **fetched each time**: a source change takes effect immediately.
	lane := "6"
	budget := 2 * time.Second
	c.Runtime = func() RuntimeConfig {
		return RuntimeConfig{Lane: lane, CheckInBudget: budget}
	}
	if got := c.laneVersion(); got != "6" {
		t.Fatalf("Runtime lane = %q, want 6", got)
	}
	if got := c.checkInBudget(); got != budget {
		t.Fatalf("Runtime budget = %v, want %v", got, budget)
	}
	lane = "7"
	budget = 3 * time.Second
	if got := c.laneVersion(); got != "7" {
		t.Fatalf("pull-based should take effect on the next read, got %q", got)
	}
	if got := c.checkInBudget(); got != budget {
		t.Fatalf("pull-based budget should take effect on the next read, got %v", got)
	}
}

// TestRuntimeEmptyFallsBack verifies empty Runtime values fall back to the instance / default value.
func TestRuntimeEmptyFallsBack(t *testing.T) {
	c := &Client{Runtime: func() RuntimeConfig { return RuntimeConfig{} }}
	c.SetLane("5")
	if got := c.laneVersion(); got != "5" {
		t.Fatalf("empty Runtime lane should fall back to the instance value, got %q", got)
	}
	if got := c.checkInBudget(); got != checkInAttemptTimeout {
		t.Fatalf("empty Runtime budget should fall back to the default %v, got %v", checkInAttemptTimeout, got)
	}
}
