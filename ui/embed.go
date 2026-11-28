// Package ui embeds the console into velod, so deployment needs no asset server.
//
// The go:embed line below copies the listed files into the compiled program at
// build time. When you add a new UI file, also add it here AND to the allowed
// paths in internal/api/server.go, otherwise the browser gets a 404.
package ui

import "embed"

// Files is the explicit asset list. Source tests and development files are not
// embedded accidentally when this directory grows.
//
//go:embed index.html styles.css app.js api.js components.js forms.js tasks.js overview.js containers.js container-form.js networks.js storage.js terminal.js sessions.js
var Files embed.FS
