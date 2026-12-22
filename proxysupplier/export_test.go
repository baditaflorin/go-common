package proxysupplier

import "testing"

// UseWebshareCatalogForTest points catalog fetches at url for the test, for proxysupplier_test,
// which builds suppliers through NewFromConfig and drives egressproxy over them.
func UseWebshareCatalogForTest(t *testing.T, url string) {
	withWebshareDirectBaseURL(t, url)
}
