package server

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/blobstore"
	actool "github.com/Autumn-27/norma/tool"
)

// Task 1.2: deferred readback tools are registered in UnlockSet and
// DeferredInfo.GlobalNames (stable prompt block), never in the resident schema.
func TestArtifactToolsDeferredWiring(t *testing.T) {
	agent.InstallBlobSpillStore(blobstore.New(t.TempDir(), nil))
	t.Cleanup(func() { agent.InstallBlobSpillStore(nil) })

	asm := &agentAssembly{}
	extra, def, cleanup := asm.rebuild(context.Background(), nil, t.TempDir(), nil, func() {})
	cleanup()

	want := map[string]bool{blobstore.ReadArtifactSliceName: false, blobstore.SearchArtifactName: false}
	for _, t := range extra {
		if _, ok := want[t.Name()]; ok {
			want[t.Name()] = true
		}
	}
	for name := range want {
		if !want[name] {
			t.Fatalf("deferred tool %q not in assembled extras", name)
		}
		if def.Unlock == nil || !def.Unlock.Has(name) {
			t.Fatalf("deferred tool %q not unlocked", name)
		}
		foundGlobal, foundDeferred := false, false
		for _, n := range def.GlobalNames {
			if n == name {
				foundGlobal = true
			}
		}
		for _, n := range def.Deferred {
			if n == name {
				foundDeferred = true
			}
		}
		if !foundGlobal || !foundDeferred {
			t.Fatalf("deferred tool %q missing from GlobalNames/Deferred: %v/%v", name, foundGlobal, foundDeferred)
		}
		block := actool.RenderDeferredToolsBlock(def.GlobalNames)
		if !strings.Contains(block, name) {
			t.Fatalf("name block missing %q", name)
		}
	}
}
