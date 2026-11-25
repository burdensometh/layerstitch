package fixture

import (
	"fmt"
	"net/http"
	"strings"

	"layerstitch/oci"
)

func (d *Data) Registry() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
			w.WriteHeader(http.StatusOK)
			return
		}
		pieces := strings.Split(r.URL.Path, "/")
		if len(pieces) != 5 || pieces[1] != "v2" || pieces[2] != "fixture" {
			http.NotFound(w, r)
			return
		}
		id := oci.Digest(pieces[4])
		if pieces[3] == "manifests" && pieces[4] == "stable" {
			id = d.Top.Digest
		}
		data, found := d.Objects[id]
		kind := d.Types[id]
		isManifest := kind == oci.IndexType || kind == oci.ManifestType
		if !found || isManifest && pieces[3] != "manifests" || !isManifest && pieces[3] != "blobs" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Docker-Content-Digest", string(id))
		w.Header().Set("Content-Length", fmt.Sprint(len(data)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	})
}
