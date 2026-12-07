package cli

import "github.com/modulecollective/moe/internal/dash"

// The idea workflow is retired: work is captured as an sdlc run whose
// design canvas holds the brief. It stays registered with no stages, the
// way chat is, so closed and promoted ideas still load and their pages
// render.

func init() {
	w := NewWorkflow(dash.IdeaWorkflow)
	w.RegisterDoc(dash.IdeaDocID)
	RegisterWorkflow(w)
}
