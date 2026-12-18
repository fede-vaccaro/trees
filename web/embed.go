// Package webui embeds the compiled TypeScript UI and styles.
package webui

import "embed"

//go:embed dist/*
var FS embed.FS
