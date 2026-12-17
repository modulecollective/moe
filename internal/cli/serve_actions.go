package cli

import (
	"slices"

	"github.com/modulecollective/moe/internal/serve"
)

// serveWorkflowDecl is the declaration a workflow makes at init() time
// — next to its registerGroup call, mirroring registerCascadeDispatcher
// — about how `moe serve` should front its runs. Declaring nothing
// keeps today's read-only per-run page; the decl is the opt-in.
//
// The run page offers each registered stage verb (group.Lookup(stage) != nil)
// except those listed in excludeStages.
type serveWorkflowDecl struct {
	// excludeStages are registered stage verbs the web must not act on.
	excludeStages []string
	// reopen offers Reopen on the workflow's closed and merged runs: a
	// fresh parked run from the prior's design, through serve's ReopenRun.
	reopen bool
}

var serveWorkflowDecls = map[string]serveWorkflowDecl{}

// registerServeWorkflow records a workflow's serve declaration. Called
// from the workflow's init(); panics on duplicates — same fail-loud
// contract as registerWorkflow.
func registerServeWorkflow(workflow string, decl serveWorkflowDecl) {
	if _, dup := serveWorkflowDecls[workflow]; dup {
		panic("cli: duplicate serve declaration for workflow " + workflow)
	}
	serveWorkflowDecls[workflow] = decl
}

// lookupServeWorkflowUI composes the serve-facing view of one
// workflow's declaration: the web-visible stage verbs (ladder order,
// minus exclusions and stages with no registered verb) and whether a
// close pipeline is registered. ok=false — no
// declaration, or the paired group/workflow isn't registered — keeps
// the run read-only in serve.
func lookupServeWorkflowUI(workflow string) (serve.WorkflowUI, bool) {
	decl, ok := serveWorkflowDecls[workflow]
	if !ok {
		return serve.WorkflowUI{}, false
	}
	wf, err := lookupWorkflow(workflow)
	if err != nil {
		return serve.WorkflowUI{}, false
	}
	g, err := lookupGroup(workflow)
	if err != nil {
		return serve.WorkflowUI{}, false
	}
	var stages []string
	for _, stage := range wf.Stages() {
		if slices.Contains(decl.excludeStages, stage) {
			continue
		}
		if g.Lookup(stage) == nil {
			continue
		}
		stages = append(stages, stage)
	}
	_, hasClose := lookupCloseRegistration(workflow)
	return serve.WorkflowUI{
		Stages:  stages,
		Close:   hasClose,
		Control: operatorCascades(workflow),
		Reopen:  decl.reopen,
	}, true
}
