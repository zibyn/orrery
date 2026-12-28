package agent

import (
	"strings"
)

// registryHost applies Docker's reference rule: the first component names a
// registry when it contains "." or ":" or is "localhost"; otherwise the image
// comes from Docker Hub.
func registryHost(ref string) string {
	first, _, _ := strings.Cut(ref, "/")
	if strings.ContainsAny(first, ".:") || first == "localhost" {
		return first
	}
	return "docker.io"
}
