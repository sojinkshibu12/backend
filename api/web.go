package main

import (
	"embed"
	"io/fs"
	"net/http"
	"net/url"
)

//go:embed web/*
var webFiles embed.FS

func webApp() http.Handler {
	files, _ := fs.Sub(webFiles, "web")
	server := http.FileServerFS(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/app.js", "/style.css":
			w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Cache-Control", "no-cache")
			server.ServeHTTP(w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

func validOrigin(origin *url.URL) bool {
	if origin == nil || origin.Hostname() == "" || origin.User != nil || origin.Path != "" ||
		origin.RawQuery != "" || origin.Fragment != "" || origin.ForceQuery {
		return false
	}
	switch origin.Scheme {
	case "https":
		return true
	case "http":
		return loopbackHost(origin.Hostname())
	}
	return false
}

func loopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
