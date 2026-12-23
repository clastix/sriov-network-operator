package conformance

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	// Test files in this package must not end with `_test.go` suffix, as they are imported as go package
	_ "github.com/k8snetworkplumbingwg/sriov-network-operator/test/validation/tests"
)

func TestTest(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "SRIOV Operator validation tests")
}
