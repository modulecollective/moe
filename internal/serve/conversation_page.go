package serve

import (
	"crypto/sha256"
	"fmt"
	"net/http"
)

func (s *Server) handleConversation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.renderPage(w, r, "moe.html", struct{ RootKey string }{fmt.Sprintf("%x", sha256.Sum256([]byte(s.opts.Root)))})
}
