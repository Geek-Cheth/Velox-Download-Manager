package ui

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static/*
var embeddedFiles embed.FS

// Handler returns an http.Handler serving the embedded Web UI assets.
func Handler() (http.Handler, error) {
	sub, err := fs.Sub(embeddedFiles, "static")
	if err != nil {
		return nil, err
	}
	return http.FileServer(http.FS(sub)), nil
}
