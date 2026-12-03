//go:build !linux || !cgo

package deployobserve

import (
	"context"
	"errors"
)

func Observe(ctx context.Context, _ Target) (Observation, error) {
	if err := ctx.Err(); err != nil {
		return Observation{}, err
	}
	return Observation{}, errors.New("local deployment observation requires the Linux server build with SQLite support")
}
