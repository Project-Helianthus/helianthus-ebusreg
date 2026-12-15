//go:build !owned_teardown_fixture || release

package driver

import (
	"context"
	"net"
)

type ownedTeardownFixture struct{}

func (ownedTeardownFixture) withContext(ctx context.Context) context.Context { return ctx }

func ownedTeardownENHWrapper(_ context.Context, retirement *enhRetirement) func(net.Conn) net.Conn {
	return retirement.wrap
}

func runOwnedTeardownTask(context.Context) {}
