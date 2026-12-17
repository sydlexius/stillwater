package templates

import (
	"bytes"
	"strings"
	"testing"
)

// HTMX does not rewrite <img src>, so the tile prefixes the base path itself.
func TestPlatformBackdropsPanel_ThumbnailSrcBasePath(t *testing.T) {
	const thumb = "/api/v1/artists/a1/platform-backdrops/c1/0/thumbnail?sha256=abc"
	for _, bp := range []string{"", "/app"} {
		t.Run("base path "+bp, func(t *testing.T) {
			SetBasePath(bp)
			t.Cleanup(func() { SetBasePath("") })
			conns := []PlatformBackdropConnectionData{{Backdrops: []PlatformBackdropItemData{{ThumbnailURL: thumb}}}}
			var buf bytes.Buffer
			if err := PlatformBackdropsPanel("a1", conns).Render(testCtx(t), &buf); err != nil {
				t.Fatalf("render: %v", err)
			}
			if want := `src="` + bp + thumb + `"`; !strings.Contains(buf.String(), want) {
				t.Errorf("panel lacks %s", want)
			}
		})
	}
}
