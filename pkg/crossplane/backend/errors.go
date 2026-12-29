package backend

import (
	"context"
	"errors"
	"net"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	contract "github.com/yindia/cluster-vending/pkg/component/backend"
	"github.com/yindia/cluster-vending/pkg/helmrel"
)

// classify marks err Transient when it does not count toward giving up:
// the management API was briefly in the way (unreachable, throttled, a
// write conflict, a timeout), or the message is one of helmrel's
// transient or chart errors. Every other error counts (a webhook refusing
// the Release, an invalid object).
func classify(err error) error {
	if err == nil || contract.IsTransient(err) {
		return err
	}
	var netErr net.Error
	switch {
	case apierrors.IsServerTimeout(err), apierrors.IsTimeout(err), apierrors.IsTooManyRequests(err),
		apierrors.IsServiceUnavailable(err), apierrors.IsConflict(err), apierrors.IsInternalError(err),
		errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr):
		return contract.Transient(err)
	}
	switch helmrel.Classify(err.Error()) {
	case helmrel.ClassTransient, helmrel.ClassChart:
		return contract.Transient(err)
	default:
		return err
	}
}
