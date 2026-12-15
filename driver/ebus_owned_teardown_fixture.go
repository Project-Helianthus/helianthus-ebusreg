//go:build owned_teardown_fixture && !release

package driver

import (
	"context"
	"net"
	"testing"
)

type ownedTeardownFixture struct {
	decorate func(net.Conn) net.Conn
	task     func(context.Context)
}

type ownedTeardownFixtureKey struct{}

// NewOwnedTeardownFixture returns a fresh factory with the default owned connector.
// decorate runs below ENH retirement. task runs before the joined background scan's initial delay.
func (*Factory) NewOwnedTeardownFixture(t testing.TB, decorate func(net.Conn) net.Conn, task func(context.Context)) *Factory {
	t.Helper()
	factory := NewFactory()
	factory.teardownFixture = ownedTeardownFixture{decorate: decorate, task: task}
	return factory
}

func (f ownedTeardownFixture) withContext(ctx context.Context) context.Context {
	if f.decorate == nil && f.task == nil && ctx.Value(ownedTeardownFixtureKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, ownedTeardownFixtureKey{}, f)
}

func ownedTeardownENHWrapper(ctx context.Context, retirement *enhRetirement) func(net.Conn) net.Conn {
	fixture, _ := ctx.Value(ownedTeardownFixtureKey{}).(ownedTeardownFixture)
	if fixture.decorate == nil {
		return retirement.wrap
	}
	return func(conn net.Conn) net.Conn {
		return retirement.wrap(fixture.decorate(conn))
	}
}

func runOwnedTeardownTask(ctx context.Context) {
	fixture, _ := ctx.Value(ownedTeardownFixtureKey{}).(ownedTeardownFixture)
	if fixture.task != nil {
		fixture.task(ctx)
	}
}
