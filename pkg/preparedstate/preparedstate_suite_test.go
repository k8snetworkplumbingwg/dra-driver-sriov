package preparedstate

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPreparedState(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "PreparedState Suite")
}
