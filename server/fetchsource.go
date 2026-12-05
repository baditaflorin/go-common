package server

import (
	"net/http"
	"os"
	"strings"

	"github.com/baditaflorin/go-common/fleetfetch"
	"github.com/baditaflorin/go-common/safehttp"
)

func fetchSourceMiddleware(appName string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if appName != fetchCacheServiceAppName {
			if corpora, ok := r.URL.Query()["fetch_capture_corpus"]; ok {
				// Only services individually checked for live-only side paths may
				// advertise this mode. A shared middleware alone cannot guarantee
				// that a service has no custom HTTP client or secondary live leg.
				if !strings.EqualFold(strings.TrimSpace(os.Getenv("FLEET_CAPTURE_CORPUS_SUPPORTED")), "true") {
					http.Error(w, "fleet capture corpus is not enabled for this service", http.StatusBadRequest)
					return
				}
				if len(corpora) != 1 || corpora[0] != "fleet" {
					http.Error(w, "fetch_capture_corpus must be fleet", http.StatusBadRequest)
					return
				}
				ctx := fleetfetch.WithFleetCaptureCorpus(r.Context())
				ctx = safehttp.RequireFetchCacheContext(ctx)
				r = r.WithContext(ctx)
			}
			if captures, ok := r.URL.Query()["fetch_capture"]; ok {
				if len(captures) != 1 || (captures[0] != "shared" && captures[0] != "off") {
					http.Error(w, "fetch_capture must be shared or off", http.StatusBadRequest)
					return
				}
				if captures[0] == "shared" {
					ctx := fleetfetch.WithCaptureShared(r.Context())
					ctx = safehttp.RequireFetchCacheContext(ctx)
					r = r.WithContext(ctx)
				}
			}
		}
		values, specified := r.URL.Query()["source"]
		if !specified {
			configured, err := fleetfetch.ParseSource(os.Getenv(fleetfetch.EnvSource))
			if err == nil && configured != fleetfetch.SourceLive && fleetfetch.CaptureSharedFromContext(r.Context()) {
				http.Error(w, "fetch_capture=shared requires a live source", http.StatusBadRequest)
				return
			}
			if err == nil && configured != fleetfetch.SourceLive &&
				appName != fetchCacheServiceAppName && r.URL.Path != "/selftest" {
				ctx := safehttp.RequireFetchCacheContext(r.Context())
				next.ServeHTTP(w, r.WithContext(ctx))
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if len(values) != 1 {
			http.Error(w, "source must be specified once", http.StatusBadRequest)
			return
		}
		sourceValue := values[0]
		// This wire value is interpreted by the fetch-cache handler only;
		// other services must use source=capture-store plus the corpus flag.
		if appName == fetchCacheServiceAppName && sourceValue == "fleet-capture-store" {
			sourceValue = "capture-store"
		}
		source, err := fleetfetch.ParseSource(sourceValue)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if source != fleetfetch.SourceLive && fleetfetch.CaptureSharedFromContext(r.Context()) {
			http.Error(w, "fetch_capture=shared requires a live source", http.StatusBadRequest)
			return
		}
		ctx := fleetfetch.WithRequestSource(r.Context(), source)
		// An archive request must not escape to the live origin just because
		// a service's page-fetch client opted out of the ordinary cache path.
		// Only the fetch-cache service itself may bypass this requirement.
		// The hop header is a loop guard, not proof of caller identity, so
		// trusting it on every service would let a caller force an archive
		// request live. /selftest remains a real origin probe by contract.
		if source != fleetfetch.SourceLive && appName != fetchCacheServiceAppName && r.URL.Path != "/selftest" {
			ctx = safehttp.RequireFetchCacheContext(ctx)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
