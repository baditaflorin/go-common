package ua

import "fmt"

// BotPageURL is the public page a fleet User-Agent points at: who runs these
// visits, what they respect and how to ask to be left alone. It has to open
// for someone outside the fleet; the service repositories are private, so a
// link to one is a 404 for the site owner who reads it in a log.
const BotPageURL = "https://domainscope.scrapetheworld.org/bot"

// Build returns the standard 0crawl branded User-Agent string.
// Format: "<serviceID>/<version> (+<BotPageURL>)"
//
// The leading "<serviceID>/<version>" token is what callers and logs identify a
// service by; keep it first.
func Build(serviceID, version string) string {
	return fmt.Sprintf("%s/%s (+%s)", serviceID, version, BotPageURL)
}
