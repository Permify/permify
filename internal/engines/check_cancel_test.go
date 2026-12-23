package engines

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	base "github.com/Permify/permify/pkg/pb/base/v1"
)

var _ = Describe("check-cancel", func() {
	// slowSibling ignores cancellation for a while, like a query whose cancel is still in progress in pgx.
	slowSibling := func(ctx context.Context) (*base.PermissionCheckResponse, error) {
		time.Sleep(500 * time.Millisecond)
		return denied(&base.PermissionCheckResponseMetadata{}), nil
	}
	allow := func(ctx context.Context) (*base.PermissionCheckResponse, error) {
		return allowed(&base.PermissionCheckResponseMetadata{}), nil
	}
	deny := func(ctx context.Context) (*base.PermissionCheckResponse, error) {
		return denied(&base.PermissionCheckResponseMetadata{}), nil
	}

	Context("Decided Checks", func() {
		It("Union: should not wait for canceled siblings", func() {
			start := time.Now()
			resp, err := checkUnion(context.Background(), []CheckFunction{allow, slowSibling}, 2)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetCan()).Should(Equal(base.CheckResult_CHECK_RESULT_ALLOWED))
			Expect(time.Since(start)).Should(BeNumerically("<", 250*time.Millisecond))
		})

		It("Intersection: should not wait for canceled siblings", func() {
			start := time.Now()
			resp, err := checkIntersection(context.Background(), []CheckFunction{deny, slowSibling}, 2)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetCan()).Should(Equal(base.CheckResult_CHECK_RESULT_DENIED))
			Expect(time.Since(start)).Should(BeNumerically("<", 250*time.Millisecond))
		})

		It("Exclusion: should not wait for canceled siblings", func() {
			start := time.Now()
			resp, err := checkExclusion(context.Background(), []CheckFunction{deny, slowSibling}, 2)
			Expect(err).ShouldNot(HaveOccurred())
			Expect(resp.GetCan()).Should(Equal(base.CheckResult_CHECK_RESULT_DENIED))
			Expect(time.Since(start)).Should(BeNumerically("<", 250*time.Millisecond))
		})
	})
})
