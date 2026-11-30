package cli

import "github.com/modulecollective/moe/internal/dash"

// The retired workflow remains registered so its original canvases and native
// transcripts stay readable. It has no stage, dispatcher or reopen path.
const chatWorkflow = dash.ChatWorkflow
const chatDoc = dash.ChatDocID

func init() {
	g := NewCommandGroup(chatWorkflow, "retired project-chat history")
	g.Register(closeCommand(chatWorkflow, "Close chat run %s/%s", releaseWorkspaceCleanup))
	g.Register(harvestCommand(chatWorkflow))
	g.Register(&Command{Shared: []sharedOperation{canvasReadOperation(chatWorkflow, chatDoc)}, Name: "cat", Summary: "read the historical chat canvas", Run: runCat(chatWorkflow, chatDoc)})
	g.Register(&Command{Shared: []sharedOperation{logReadOperation(chatWorkflow, chatDoc)}, Name: "log", Summary: "read original project-chat transcripts", Run: runLog(chatWorkflow, chatDoc)})
	RegisterGroup(g)
	w := NewWorkflow(chatWorkflow)
	w.RegisterDoc(chatDoc)
	RegisterWorkflow(w)
}
