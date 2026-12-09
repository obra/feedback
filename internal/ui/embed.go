package ui

import (
	"bytes"
	"embed"
	"html/template"
	"io/fs"
	"net/http"
)

//go:embed templates/*.html static/*
var assets embed.FS

// PageData supplies template rendering context for Feedback HTML pages.
type PageData struct {
	Title      string
	Page       string
	Version    string
	Commit     string
	OpenTarget string
}

// Templates holds parsed HTML templates from embedded assets.
type Templates struct {
	tmpl *template.Template
}

// ParseTemplates parses all embedded HTML templates once at server startup.
func ParseTemplates() (*Templates, error) {
	t, err := template.ParseFS(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}
	return &Templates{tmpl: t}, nil
}

// StaticFS returns the embedded static assets filesystem rooted at static/.
func StaticFS() (fs.FS, error) {
	return fs.Sub(assets, "static")
}

// Render renders templateName into a buffer before writing the HTTP response.
func (t *Templates) Render(w http.ResponseWriter, status int, templateName string, data PageData) {
	var buf bytes.Buffer
	if err := t.tmpl.ExecuteTemplate(&buf, templateName, data); err != nil {
		http.Error(w, "template render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}
