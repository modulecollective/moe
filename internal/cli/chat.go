package cli

import (
	"github.com/modulecollective/moe/internal/dash"
	"io"
)

// The retired workflow remains registered so its original canvases and native
// transcripts stay readable. It has no stage, dispatcher or reopen path.
const chatWorkflow = dash.ChatWorkflow
const chatDoc = dash.ChatDocID

func init() {
	g := NewCommandGroup(chatWorkflow, "retired project-chat history")
	for _, name := range []string{"new", "chat"} {
		g.Register(&Command{Name: name, Summary: "retired; use /chat or :moe inside moe ui", Run: runChat})
	}
	g.Register(closeCommand(chatWorkflow, "Close chat run %s/%s", releaseWorkspaceCleanup))
	g.Register(harvestCommand(chatWorkflow))
	g.Register(&Command{Name: "cat", Summary: "read the historical chat canvas", Run: runCat(chatWorkflow, chatDoc)})
	g.Register(&Command{Name: "log", Summary: "read original project-chat transcripts", Run: runLog(chatWorkflow, chatDoc)})
	RegisterGroup(g)
	w := NewWorkflow(chatWorkflow)
	w.RegisterDoc(chatDoc)
	RegisterWorkflow(w)
}
func runChat(_ []string, _ io.Writer, stderr io.Writer) int {
	moePrintln(stderr, "Project chats are retired. Use /chat on the web or :moe inside moe ui. Historical exchanges remain readable with moe chat log and moe chat cat; closed chats do not reopen.")
	return 2
}
