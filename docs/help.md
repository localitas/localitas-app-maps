---
title: Maps
description: Geocoding, directions, and point-of-interest search
---

# Maps

Geocode addresses, get directions, and search for points of interest using OpenStreetMap data.

Full API spec: swagger.json

## API Endpoints

Method | Path | Description
GET | /api/geocode?q={query} | Geocode address to lat/lon
GET | /api/directions?from={addr}&to={addr}&mode={mode} | Turn-by-turn directions
GET | /api/poi/search?q={query}&category={cat} | Search nearby POIs
GET | /api/poi/autocomplete?q={prefix} | Autocomplete POI names
POST | /api/poi/import | Import POI data from OpenStreetMap
GET | /api/basemap?wait={id}&timeout={30s} | The offline basemap's region and any install under way; with wait, once that install ended
POST | /api/basemap | Install a region of the basemap (admin)
DELETE | /api/basemap/{id} | Remove a region, or stop its install (admin)
GET | /basemaps/{id}.pmtiles | An installed region's tiles, by HTTP Range requests

## Offline Map

Until a region is installed, the map's tiles come from openstreetmap.org, straight to your browser, so the map needs the internet. Install your family's region once and the map draws it from your own cluster, with no internet at all.

To install a region (admins):

1. Move and zoom the map until the area you want fills the screen.
2. Open **Offline map** under the search boxes.
3. Name the region (for example, Home) and choose the detail: towns and main roads, neighbourhoods, streets, or buildings and paths. Each step of detail makes the region about four times larger.
4. Choose **Install the area on screen**.

The app cuts the area out of the newest [Protomaps](https://docs.protomaps.com/basemaps/downloads) daily world build, the way `pmtiles extract --bbox --maxzoom` does: it reads only the bytes of your area, a range at a time. A dropped connection is picked up from the byte it stopped at, and the panel shows how much has arrived. A city at street detail is tens of megabytes; a whole country is gigabytes.

The finished region is kept as a file of the cluster, **Localitas › Maps › <name>.pmtiles**, so it is replicated and backed up like any other file. Everyone's map then draws it. Installing another region replaces it, and the old file goes to the trash. **Remove** goes back to openstreetmap.org's tiles.

An admin can give another build to cut from, the URL of any clustered PMTiles archive served with byte ranges (a copy kept on your own server, say).

The map data is © OpenStreetMap contributors, under the Open Database License, as the map's corner says.

```bash
# Install a region with the API (admin)
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"name":"Home","min_lon":-6.33,"min_lat":49.90,"max_lon":-6.27,"max_lat":49.94,"max_zoom":14}' \
  $CORE_URL/apps/ext/maps/api/basemap

# See how far it is
curl -H "Authorization: Bearer $TOKEN" $CORE_URL/apps/ext/maps/api/basemap

# Wait, up to 30 seconds a call, for install <id> to end
curl -H "Authorization: Bearer $TOKEN" "$CORE_URL/apps/ext/maps/api/basemap?wait=<id>&timeout=30s"
```

## Geocoding

Convert an address or place name to geographic coordinates. Results are cached locally.

GET /api/geocode?q=Golden+Gate+Bridge

## Directions

Get turn-by-turn directions between two locations. Modes: auto, car, bike, foot.

GET /api/directions?from=San+Francisco&to=Oakland&mode=car

## Points of Interest

Search for nearby businesses, landmarks, and other points of interest. Results come from Nominatim and can be imported into local storage.

## Data Sources

The app uses Nominatim (OpenStreetMap) for geocoding and POI search. Location bias is applied based on your configured region to prioritize local results.

## Caching

Geocoding results are cached locally in SQLite. Repeated lookups for the same address return cached coordinates without hitting external APIs.

## Web Interface

The browser UI displays an interactive map for searching locations, viewing geocoded results, and exploring nearby points of interest.

## Build & Deploy

Run these in the app's repository, `~/localitas-app-maps`.

### Version

```bash
bin/maps-server --version
```

### Build from source

```bash
# Native binary (bin/maps-server)
make build

# Linux binary the Docker image is built from, for the Docker daemon's
# architecture (maps-server-linux-arm64 on Apple silicon); LINUX_ARCH=amd64 overrides
make build-linux
```

Both run `make lint` (gofmt and go vet) first; `make test` runs the lint step and then the tests.

### Run natively

```bash
make start   # builds bin/maps-server, writes the launchd service com.localitas.app.maps for bin/maps-server and loads it on port 9207
make stop
make logs    # follows ~/.localitas/logs/maps/stdout.log
```

The app announces itself to core when it starts, and core serves it at `/apps/ext/maps/`.

### Docker

```bash
make build-docker   # builds the Linux binary and the maps:latest image
make start-docker   # runs container "maps" on port 9207, labelled localitas.app=true
make stop-docker
make logs-docker
```

Core registers containers labelled `localitas.app=true` once Docker reports them healthy.

### Publish

```bash
# Run the tests, build the image, push ghcr.io/localitas/localitas-app-maps:latest and :<VERSION>
make docker-push

# Build dist/maps-server-darwin-arm64 and dist/maps-server-darwin-amd64
# and create GitHub release vX.Y.Z on this repository with them
make release VERSION=vX.Y.Z
```

`VERSION` defaults to `git describe --tags --always --dirty`.

### Download

Pre-built macOS binaries are on the [releases page](https://github.com/localitas/localitas-app-maps/releases):
- `maps-server-darwin-arm64` (Apple Silicon)
- `maps-server-darwin-amd64` (Intel)

Every push to `main` publishes a release: `.github/workflows/release.yml` runs the tests and releases both binaries as `v0.1.<commit count>.<UTC timestamp>`. `make release` publishes one by hand.

Download with the GitHub CLI:

    gh release download --repo localitas/localitas-app-maps --pattern 'maps-server-*'
