package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/blobstore"
	"github.com/Autumn-27/artex/db"
)

// Task 1.2: startup wiring registers blobstore.Store.Put as the norma SpillHook
// and exposes the two deferred readback tools.
func TestInstallBlobSpillStoreAndDeferredTools(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("DSN: %v", err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	var taskA, taskB int64
	for i, name := range []string{"arch12-spill-a", "arch12-spill-b"} {
		expID, err := d.CreateExploration("arch12 spill "+name, "artifact spill test")
		if err != nil {
			t.Fatalf("CreateExploration: %v", err)
		}
		var id int64
		if err := d.QueryRow(`INSERT INTO tasks(name, description, goal, exploration_id)
VALUES($1,'artifact spill test','artifact spill test',$2) RETURNING id`, name, expID).Scan(&id); err != nil {
			t.Fatalf("insert task: %v", err)
		}
		if i == 0 {
			taskA = id
		} else {
			taskB = id
		}
	}
	root := t.TempDir()
	store := blobstore.New(root, d)
	installed := InstallBlobSpillStore(store)
	if installed == nil {
		t.Fatal("InstallBlobSpillStore returned no hook")
	}
	t.Cleanup(func() { InstallBlobSpillStore(nil) })

	tools, names := BlobSpillTools()
	if len(tools) != 2 || len(names) != 2 {
		t.Fatalf("expected 2 deferred artifact tools, got %d/%d", len(tools), len(names))
	}
	unlock := actool.NewUnlockSet(names...)
	for _, n := range names {
		if !unlock.Has(n) {
			t.Fatalf("deferred name %q not in UnlockSet", n)
		}
	}

	// Same content under two tasks spills to one physical file but two logical refs.
	body := strings.Repeat("A", (8<<10)+100)
	out := actool.Capture(&actool.ToolContext{TaskID: taskA, OutputDir: t.TempDir()}, body)
	if !strings.Contains(out, "<persisted-output>") || !strings.Contains(out, "blob_ref=blob:") {
		t.Fatalf("Capture did not spill via blobstore hook: %q", out[:min(len(out), 200)])
	}
	blobRef := artifactRefFromSummary(t, out)
	outB := actool.Capture(&actool.ToolContext{TaskID: taskB, OutputDir: t.TempDir()}, body)
	if !strings.Contains(outB, "blob_ref=blob:") {
		t.Fatalf("second Capture did not spill: %q", outB[:min(len(outB), 200)])
	}
	if artifactRefFromSummary(t, outB) != blobRef {
		t.Fatal("identical content should map to the same blob_ref")
	}
	entries, err := os.ReadDir(filepath.Join(root, "_blobs", "sha256", blobRef[5:7]))
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected exactly 1 physical file, got %v err=%v", entries, err)
	}

	// Cross-task readback via the installed tools is refused (a blob owned only
	// by taskA; CAS-deduped blobs intentionally have logical refs for both tasks).
	unique, err := store.Put(taskA, []byte("taskA-unique-secret\n"))
	if err != nil {
		t.Fatalf("Put(unique): %v", err)
	}
	uniqueRef := blobstore.FormatRef(unique)
	for _, tool := range tools {
		b, _ := json.Marshal(map[string]any{
			"blob_ref": uniqueRef, "start_line": 1, "end_line": 2, "pattern": "taskA-unique",
		})
		res, err := tool.Call(context.Background(), b, &actool.ToolContext{TaskID: taskB})
		if err != nil || !res.IsError || strings.Contains(res.Flatten(), "taskA-unique-secret") {
			t.Fatalf("cross-task tool %s should be refused (err=%v res=%v)", tool.Name(), err, res.Flatten())
		}
	}
}

func artifactRefFromSummary(t *testing.T, out string) string {
	t.Helper()
	const prefix = "blob_ref="
	i := strings.Index(out, prefix)
	if i < 0 {
		t.Fatalf("no blob_ref in summary: %q", out)
	}
	rest := out[i+len(prefix):]
	if j := strings.IndexAny(rest, " \t\n,;"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}
