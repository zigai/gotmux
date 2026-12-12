//go:build !linux

package sweep

import "context"

func referencing(ctx context.Context, cleanDir string, prefix string) ([]int, error) {
	return referencingPS(ctx, cleanDir, prefix)
}
