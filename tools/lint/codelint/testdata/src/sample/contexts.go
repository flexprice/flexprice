package sample

import (
	"context"
	"fmt"
)

// A package outside the business layers: the ctx rule still applies because a
// ctx in scope is a ctx to pass on; the error and struct rules do not.
type holder struct {
	ctx context.Context
}

func withCtx(ctx context.Context) error {
	_ = context.Background() // want `CL010: context.Background\(\) inside a function that has .ctx.`
	return fmt.Errorf("plain is fine here")
}
