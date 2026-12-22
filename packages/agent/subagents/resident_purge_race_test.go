package subagents

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A purge running beside Reconcile must neither cause warnings nor see removed
// children come back.
func TestReconcileRacingPrune(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps resident children")
	}
	root := t.TempDir()
	for range 40 {
		oldResidentForPrune(t, root)
	}
	p := ResidentPruner{Root: root, Cutoff: time.Now().Add(-7 * 24 * time.Hour)}
	candidates, notices, err := p.Scan(t.Context())
	if err != nil || len(notices) != 0 || len(candidates) != 40 {
		t.Fatalf("scan: %d, %v, %v", len(candidates), notices, err)
	}
	start, done := make(chan struct{}), make(chan []error)
	go func() {
		<-start
		var failures []error
		for range 5 {
			failures = append(failures, NewResidentManager(root, nil).Reconcile()...)
		}
		done <- failures
	}()
	close(start)
	var kept []string
	for _, c := range candidates {
		if err := p.Delete(t.Context(), c); err != nil {
			if !errors.Is(err, ErrResidentLeaseBusy) && !errors.Is(err, ErrPruneKept) {
				t.Errorf("delete: %v", err)
			}
			kept = append(kept, c.ID)
		}
	}
	if failures := <-done; len(failures) != 0 {
		t.Fatalf("reconcile: %v", failures)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != len(kept) {
		t.Fatalf("remaining %v, kept %v, %v", entries, kept, err)
	}
	for _, id := range kept {
		if _, err := os.Lstat(filepath.Join(root, id, residentTranscriptName)); err != nil {
			t.Fatal(err)
		}
	}
}
