package serve

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/modulecollective/moe/internal/rundiff"
	"github.com/modulecollective/moe/internal/rundiff/rundifftest"
)

// diffServer serves run alpha/fix-it with the rundifftest fixture as its
// source tree and build as its diff stage.
func diffServer(t *testing.T) (*Server, rundiff.Source) {
	t.Helper()
	root := t.TempDir()
	seedRun(t, root, "alpha", "fix-it", "sdlc")
	src := rundifftest.Repo(t)
	return newTestServer(t, Options{
		Addr:           "127.0.0.1:0",
		Root:           root,
		CanvasCheckout: func(_, _, _ string) (string, error) { return root, nil },
		RunSource:      func(_, _ string) (rundiff.Source, error) { return src, nil },
		DiffStage:      func(_, _ string) string { return "build" },
	}), src
}

const diffPage = "/run/alpha/fix-it/canvas/build/diff"

// TestDiffPageShowsPictureSides: a picture file shows its two sides as
// images in place of the binary note, each served from the diff's own
// blob with its picture type; other binaries keep the note, and a blob
// that is not a picture side of the diff is not served.
func TestDiffPageShowsPictureSides(t *testing.T) {
	s, src := diffServer(t)
	page := getOK(t, s, diffPage)
	d, err := rundiff.Read(src)
	if err != nil {
		t.Fatal(err)
	}
	img := d.FileOn(rundifftest.Image, rundiff.Run)
	for _, want := range []string{
		`<figcaption>Before</figcaption><a href="` + diffPage + `/blob/` + img.OldBlob + `">`,
		`<figcaption>After</figcaption><a href="` + diffPage + `/blob/` + img.NewBlob + `">`,
		`alt="logo.png"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if n := strings.Count(page, "Binary file: no lines to show."); n != 1 {
		t.Errorf("binary notes = %d, want 1 (bin.dat only)", n)
	}
	for id, want := range map[string]string{img.OldBlob: rundifftest.ImageBase, img.NewBlob: rundifftest.ImageRun} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", diffPage+"/blob/"+id, nil))
		if rr.Code != http.StatusOK || rr.Body.String() != want {
			t.Fatalf("blob %s = %d %q", id, rr.Code, rr.Body.String())
		}
		h := rr.Header()
		if h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
			t.Fatalf("blob %s headers = %v", id, h)
		}
	}
	bin := d.FileOn(rundifftest.Binary, rundiff.Run)
	mod := d.FileOn(rundifftest.Modified, rundiff.Run)
	for _, path := range []string{
		diffPage + "/blob/" + bin.NewBlob,                          // a binary, not a picture
		diffPage + "/blob/" + mod.NewBlob,                          // source text
		diffPage + "/blob/" + strings.Repeat("0", 40),              // nothing
		"/run/alpha/fix-it/canvas/design/diff/blob/" + img.NewBlob, // not the diff stage
	} {
		rr := httptest.NewRecorder()
		s.Handler().ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", path, rr.Code)
		}
	}
	if regexp.MustCompile(`<img[^>]+bin\.dat`).MatchString(page) {
		t.Error("bin.dat shown as a picture")
	}
}
