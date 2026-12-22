package commands

import "github.com/wendylabsinc/wendy/go/internal/shared/projectlayers"

func readOptionalSignature(path string) ([]byte, error) {
	return projectlayers.ReadOptionalSignature(path)
}
