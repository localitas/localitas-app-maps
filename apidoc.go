package maps

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"strings"

	client "github.com/localitas/localitas-go"
)

var MapsAPIDoc = client.APISpec{
	AppName:     "Maps",
	Version:     "0.1.0",
	Description: "Geocoding and driving/walking/cycling directions using OpenStreetMap + OSRM",
	Keywords:    []string{"maps", "map", "directions", "route", "navigate", "navigation", "geocode", "address", "location", "driving", "walking", "cycling", "distance", "ETA"},
	Endpoints: []client.APIEndpoint{
		{
			Method:  "GET",
			Path:    "/api/geocode",
			Summary: "Geocode an address to coordinates",
			QueryParams: []client.APIParam{
				{Name: "q", Type: "string", Required: true, Description: "Address or place name"},
			},
			Response: &client.APIBody{ContentType: "application/json", Example: `{"name":"San Francisco, CA","lat":37.7749,"lon":-122.4194}`},
		},
		{
			Method:  "GET",
			Path:    "/api/directions",
			Summary: "Get driving/walking/cycling directions with route geometry",
			QueryParams: []client.APIParam{
				{Name: "from", Type: "string", Required: true, Description: "Starting address"},
				{Name: "to", Type: "string", Required: true, Description: "Destination address"},
				{Name: "mode", Type: "string", Description: "auto (default), car, bike, or foot"},
			},
			Response: &client.APIBody{ContentType: "application/json", Example: `{"from":{"name":"...","lat":37.77,"lon":-122.41},"to":{"name":"...","lat":37.33,"lon":-121.89},"mode":"car","distance":"48.2 mi","duration":"52 min","steps":[{"instruction":"Start on Market St","distance":"0.3 mi"}],"route_coords":[[37.77,-122.41],[37.33,-121.89]]}`},
		},
		{
			Method:  "GET",
			Path:    "/api/basemap",
			Summary: "The offline basemap: the region the map draws, and the newest install asked for when it is another",
			QueryParams: []client.APIParam{
				{Name: "wait", Type: "string", Description: "A region's ID: answer once its install ended (a long poll)"},
				{Name: "timeout", Type: "string", Description: "How long wait waits, such as 30s (the default; at most 1m)"},
			},
			Response: &client.APIBody{ContentType: "application/json", Example: `{"installed":{"id":"01KD...","name":"Home","min_lon":-6.33,"min_lat":49.9,"max_lon":-6.27,"max_lat":49.94,"min_zoom":0,"max_zoom":14,"source_url":"https://build.protomaps.com/20261230.pmtiles","status":"installed","bytes_done":282318,"bytes_total":282318,"file_id":"01KD...","file_size":282318,"file_hash":"9f2c...","created_at":1798700000,"updated_at":1798700060},"latest":null}`},
		},
		{
			Method:      "POST",
			Path:        "/api/basemap",
			Summary:     "Install a region of the basemap (admin): cut from a Protomaps build and kept as a managed file of the cluster",
			RequestBody: &client.APIBody{ContentType: "application/json", Example: `{"name":"Home","min_lon":-6.33,"min_lat":49.9,"max_lon":-6.27,"max_lat":49.94,"max_zoom":14,"source":""}`},
			Response:    &client.APIBody{ContentType: "application/json", Example: `{"installed":null,"latest":{"id":"01KD...","name":"Home","status":"installing","bytes_done":0,"bytes_total":0}}`},
		},
		{
			Method:  "DELETE",
			Path:    "/api/basemap/{id}",
			Summary: "Remove a region (admin), or stop its install: its file goes to the trash and the map draws OpenStreetMap's tiles again",
		},
		{
			Method:  "GET",
			Path:    "/basemaps/{id}.pmtiles",
			Summary: "An installed region's PMTiles archive, served by HTTP Range requests (206, If-Range, 416), its ETag the bytes' SHA-256",
		},
	},
}

func HandleSwagger(w http.ResponseWriter, r *http.Request) {
	MapsAPIDoc.ServeHTTP(w, r)
}

func RenderDocsHTML(doc client.APISpec) template.HTML {
	var sb strings.Builder
	sb.WriteString(`<h3 style="font-size: 0.875rem; font-weight: 600; text-transform: uppercase; letter-spacing: 0.05em; color: var(--color-text-secondary); margin-bottom: 1rem;">API</h3><div class="accordion-list">`)
	for _, ep := range doc.Endpoints {
		title := fmt.Sprintf("%s %s — %s", ep.Method, ep.Path, ep.Summary)
		sb.WriteString(fmt.Sprintf(`<details class="glass-panel" style="border-radius: 0.5rem; margin-bottom: 0.5rem;"><summary style="padding: 0.75rem 1rem; cursor: pointer; font-weight: 500; color: var(--color-text-primary);">%s</summary><div style="padding: 0 1rem 0.75rem; font-size: 0.875rem; color: var(--color-text-secondary);">`, template.HTMLEscapeString(title)))
		if len(ep.QueryParams) > 0 {
			sb.WriteString("<p>")
			for i, p := range ep.QueryParams {
				if i > 0 {
					sb.WriteString(", ")
				}
				sb.WriteString(fmt.Sprintf("<code>%s</code>", p.Name))
				if p.Required {
					sb.WriteString(" (required)")
				}
			}
			sb.WriteString("</p>")
		}
		if ep.Response != nil {
			sb.WriteString(fmt.Sprintf(`<pre style="background: var(--color-bg-base); padding: 0.75rem; border-radius: 0.375rem; overflow-x: auto; font-size: 0.8125rem;">%s</pre>`, template.HTMLEscapeString(prettyJSON(ep.Response.Example))))
		}
		sb.WriteString(`</div></details>`)
	}
	sb.WriteString(`</div>`)
	return template.HTML(sb.String())
}

func prettyJSON(s string) string {
	var v interface{}
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return s
	}
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}
