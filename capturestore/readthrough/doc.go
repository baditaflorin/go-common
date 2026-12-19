// Package readthrough provides a fleet-wide read-through cache client backed by
// the capture store (capsule). Callers supply a URL, a FetchFunc, and freshness
// options; fresh hits are served directly from the capsule without any external
// HTTP request, stale hits send conditional validators (ETag / If-Modified-Since)
// and refresh TTL on 304 Not Modified without re-uploading the body, and misses
// write back fetched bodies synchronously or asynchronously.
package readthrough
