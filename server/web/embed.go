// Package web embeds the built Web editor (server/web/dist) into the
// inote-server binary. Run `npm run build` in server/web after changing the
// frontend source; the resulting dist/ is committed and embedded here.
package web

import (
	"embed"
	"io/fs"
)

//go:embed dist
var distFS embed.FS

// Dist returns the embedded frontend build output rooted at dist/.
func Dist() fs.FS {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		// dist is embedded at compile time; a missing subtree is impossible.
		panic("web: embedded dist missing: " + err.Error())
	}
	return sub
}
