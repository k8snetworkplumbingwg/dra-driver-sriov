package preparedstate

import (
	"testing"
	"time"

	"github.com/onsi/gomega"
)

func TestKeyedLocks(t *testing.T) {
	g := gomega.NewWithT(t)
	locks := newKeyedLocks()
	locks.LockKey("first")
	done := make(chan error, 1)
	go func() {
		locks.LockKey("first")
		done <- locks.UnlockKey("first")
	}()
	g.Eventually(func() int {
		locks.mu.Lock()
		defer locks.mu.Unlock()
		return locks.entries["first"].refs
	}, time.Second).Should(gomega.Equal(2))

	other := make(chan error, 1)
	go func() {
		locks.LockKey("other")
		other <- locks.UnlockKey("other")
	}()
	g.Eventually(other).Should(gomega.Receive(gomega.BeNil()))
	g.Expect(done).NotTo(gomega.Receive())
	g.Expect(locks.UnlockKey("first")).To(gomega.Succeed())
	g.Eventually(done).Should(gomega.Receive(gomega.BeNil()))
	g.Expect(locks.entries).To(gomega.BeEmpty())
}
