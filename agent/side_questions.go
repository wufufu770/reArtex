package agent

import (
	"context"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/agentcore"
)

func attachSideCapture(ctx context.Context, opts *agentcore.Options) context.Context {
	ri := RunInfoFrom(ctx)
	p := sidequestion.Parent{TaskID: ri.TaskID, ExplorationID: ri.ExplorationID, IntentID: ri.IntentID}
	if strings.HasPrefix(ri.SessionID, "conv-") {
		// Only a positive id is a conversation identity: conv-0 / conv--5 (and
		// non-numeric suffixes) must not become 0/negative parent ids.
		if id, err := strconv.ParseInt(strings.TrimPrefix(ri.SessionID, "conv-"), 10, 64); err == nil && id > 0 {
			p.ConversationID = id
		}
	}
	// A group-chat member legitimately carries both a conversation and a task in
	// RunInfo. The side checkpoint belongs to one arm only (conversation wins);
	// RunInfo itself is left untouched for the rest of the run.
	p = db.NormalizeSideParent(p)
	if p.ConversationID == 0 && (p.TaskID == 0 || p.ExplorationID == 0) {
		return ctx
	}
	ctx, opts.Deps = sidequestion.Attach(ctx, p, opts.Deps, opts.Provider)
	return ctx
}
