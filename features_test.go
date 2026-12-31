package main

import (
	"reflect"
	"testing"

	"github.com/robdevops/signalbot/internal/features/groupctx"
	"github.com/robdevops/signalbot/internal/features/mcp"
)

// mcp comes after every feature with a command, as a server's fallback
// takes any /word left; only groupctx, which has none, is after it.
func TestFallbackIsLast(t *testing.T) {
	last := features[len(features)-2:]
	if reflect.ValueOf(last[0]).Pointer() != reflect.ValueOf(mcp.Register).Pointer() || reflect.ValueOf(last[1]).Pointer() != reflect.ValueOf(groupctx.Register).Pointer() {
		t.Error("the last features aren't mcp and groupctx")
	}
}
