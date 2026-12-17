package main

import "testing"

// TestFanartRemovalWiring boots the real service stack and pins the #3175 S2c
// wiring in main.go: the shared removal recorder exists and reaches the API
// router, the rule pipeline, both fixers and the publisher, and the scanner
// holds the removal ledger. Dropping any wiring line in wireRuleEngine or
// buildServices turns this red.
func TestFanartRemovalWiring(t *testing.T) {
	app := newTestApp(t)
	cleanup := initLogging(t, app)
	defer cleanup()
	if err := app.openStorage(); err != nil {
		t.Fatalf("openStorage: %v", err)
	}
	defer func() { _ = app.db.Close() }()
	if err := app.wireSecurity(); err != nil {
		t.Fatalf("wireSecurity: %v", err)
	}
	if err := app.buildServices(); err != nil {
		t.Fatalf("buildServices: %v", err)
	}

	if app.fanartRemovals == nil {
		t.Fatal("the shared fanart removal recorder was not created at boot")
	}
	if !app.fanartRemovals.LedgerWired() {
		t.Error("the fanart removal recorder has no ledger: removals would be deleted but never recorded")
	}
	if app.router.FanartRemovalRecorder() == nil {
		t.Error("the router was not wired with the fanart removal recorder")
	}
	if app.pipeline.FanartRemovalRecorder() == nil {
		t.Error("the rule pipeline was not wired with the fanart removal recorder")
	}
	if app.imageDupFixer.FanartRemovalRecorder() == nil {
		t.Error("the duplicate fixer was not wired with the fanart removal recorder")
	}
	if app.extraneousFixer.FanartRemovalRecorder() == nil {
		t.Error("the extraneous-images fixer was not wired with the fanart removal recorder")
	}
	if app.publisher.FanartRemovalRecorder() == nil {
		t.Error("the publisher was not wired with the fanart removal recorder (push repairs would not clear records)")
	}
	if !app.scannerService.RemovalLedgerWired() {
		t.Error("the scanner was not wired with the removal ledger (the scan-time clear would never run)")
	}
}
