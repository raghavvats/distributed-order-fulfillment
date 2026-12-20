package httpx

import "regexp"

var (
	uuidSegment = regexp.MustCompile(`/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	skuSegment  = regexp.MustCompile(`/[A-Z]{3}-\d{4}`)
	authSegment = regexp.MustCompile(`/auth_[0-9a-zA-Z\-]+`)
)

// RouteTemplate replaces identifiers in a URL path with placeholders so
// that span names stay low-cardinality.
func RouteTemplate(path string) string {
	path = uuidSegment.ReplaceAllString(path, "/{id}")
	path = skuSegment.ReplaceAllString(path, "/{sku}")
	return authSegment.ReplaceAllString(path, "/{authorization_id}")
}
