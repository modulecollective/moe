package serve

import (
	"html/template"
	"net/http"

	"github.com/modulecollective/moe/internal/md"
)

// linkAttrs is md.LinkAttrs for a template anchor whose destination is a
// recorded external URL (a run's PR): the attributes that open it in a
// new tab, or none for a destination that is not an http(s) link.
// Templates write it after the href, `<a href="{{.}}"{{linkattrs .}}>`.
func linkAttrs(href string) template.HTMLAttr {
	return template.HTMLAttr(md.LinkAttrs(href, ""))
}

// requestOrigin is the board's own origin as r reached it,
// scheme://host[:port], for md.Options.Origin: a Markdown link back to
// this server opens in place. serve listens on plain HTTP; a request that
// arrived over TLS counts as https.
func requestOrigin(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
