package images

import (
	"fmt"
	"os"
)

var (
	registry  string
	testImage string
)

func init() {
	registry = os.Getenv("IMAGE_REGISTRY")
	if registry == "" {
		registry = "ghcr.io/nicolaka/"
	}

	testImage = os.Getenv("TEST_IMAGE")
	if testImage == "" {
		testImage = "netshoot:v0.15"
	}
}

// Test returns the test image to be used
func Test() string {
	return fmt.Sprintf("%s%s", registry, testImage)
}
