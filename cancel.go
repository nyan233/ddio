//go:build go1.21

package ddio

import "context"

func onCancel(ctx context.Context, f func()) func() bool {
	return context.AfterFunc(ctx, f)
}
