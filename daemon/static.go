package main

import (
	"embed"
	"io/fs"
	"log"
)

//go:embed frontend
var frontendFS embed.FS

// webFS is the frontend directory at the filesystem root, so http.FileServer
// serves / → index.html and /app.js without the "frontend" prefix showing.
var webFS = func() fs.FS {
	sub, err := fs.Sub(frontendFS, "frontend")
	if err != nil {
		// Only reachable if the embed pattern stops matching its directory.
		log.Fatalf("FATAL: embedded frontend missing: %v", err)
	}
	return sub
}()
