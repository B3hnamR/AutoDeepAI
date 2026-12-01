//go:build windows

package main

import (
	"testing"
	"unsafe"
)

func TestNotifyIconDataSize(t *testing.T) {
	got := unsafe.Sizeof(notifyIconData{})
	want := uintptr(976)
	if unsafe.Sizeof(uintptr(0)) == 4 {
		want = 956
	}
	if got != want {
		t.Fatalf("sizeof(notifyIconData) = %d, want %d", got, want)
	}
}
