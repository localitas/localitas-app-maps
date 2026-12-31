package maps

import (
	"embed"
	"fmt"
	"html/template"
	"net/http"
)

//go:embed templates/*.html
var TemplatesFS embed.FS

//go:embed docs/help.md
var helpMarkdown []byte

var pageTemplates = template.Must(template.New("").Funcs(template.FuncMap{"bytes": humanBytes}).ParseFS(TemplatesFS, "templates/*.html"))

// humanBytes is n bytes as a person reads them.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func handleHelpMarkdown(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/markdown")
	w.Write(helpMarkdown)
}
