//go:build windows || darwin

package hotkey

import "context"

func (l *Listener) run(ctx context.Context) error {
	return l.physical(ctx, l.listen)
}
