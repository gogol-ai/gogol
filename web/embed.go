//go:build unix

// Package web holds the assets of the console that gogol serve offers:
// plain HTML, CSS and JavaScript, embedded in the binary, with no build
// step and no dependency. The console talks to the server
// only through the HTTP API under /api/v1/.
package web

import "embed"

// FS is the console's files, at its root: index.html, app.js, app.css and
// the modules app.js imports.
//
//go:embed *.html *.css *.js
var FS embed.FS
