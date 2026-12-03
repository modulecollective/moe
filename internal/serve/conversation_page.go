package serve

import (
	"net/http"
)

func (s *Server) handleConversation(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.renderPage(w, r, "moe.html", pageMeta{Title: "Chat", Current: "chat", Chat: true}, nil)
}
