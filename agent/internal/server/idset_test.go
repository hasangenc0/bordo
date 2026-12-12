package server

import (
	"fmt"
	"testing"
)

func TestIDSetRemembersRecentAndForgetsOld(t *testing.T) {
	var s idSet
	s.add("a")
	if !s.has("a") || s.has("b") {
		t.Fatal("basic membership")
	}
	s.add("a") // a repeat must not take a second slot
	for i := 0; i < maxAcceptedIDs; i++ {
		s.add(fmt.Sprint("id", i))
	}
	if s.has("a") {
		t.Fatal("the oldest id should have been forgotten")
	}
	if !s.has(fmt.Sprint("id", maxAcceptedIDs-1)) {
		t.Fatal("the newest id was lost")
	}
}
