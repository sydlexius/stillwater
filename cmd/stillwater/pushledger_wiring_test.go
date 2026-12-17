package main

import (
	"go/ast"
	"go/types"
	"testing"
)

// TestMainWiresTheFanartPushLedger pins the #3175 production wiring. An
// unwired publisher only logs an error and records nothing, so deleting the
// SetFanartPushLedger line keeps every behavioral test green.
//
// Mutation-proof: deleting that line from main.go makes this test FAIL.
func TestMainWiresTheFanartPushLedger(t *testing.T) {
	file, _ := parseMainGo(t)
	var calls, withLedger int
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "SetFanartPushLedger" {
			return true
		}
		calls++
		if len(call.Args) == 1 && types.ExprString(call.Args[0]) == "pushledger.New(db)" {
			withLedger++
		}
		return true
	})
	if calls != 1 || withLedger != 1 {
		t.Fatalf("main.go has %d SetFanartPushLedger call(s), %d of them passing pushledger.New(db); want exactly 1 and 1, "+
			"or Emby fanart pushes would never be recorded", calls, withLedger)
	}
}
