package sshrestore

import (
	"bytes"
	"context"
	"errors"
	"io"
)

// Stream sends data on stdin without exposing credentials or remote diagnostics.
func (e *Executor) Stream(ctx context.Context, command string, input io.Reader) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = e.Close() })
	defer stop()
	session, err := e.client.NewSession()
	if err != nil {
		return nil, errors.New("open SSH session")
	}
	defer session.Close()
	var result boundedOutput
	session.Stdin = input
	session.Stdout = &result
	if err = session.Run(command); err != nil || result.overflow {
		return nil, errors.New("remote command failed or output too large")
	}
	return result.buf.Bytes(), ctx.Err()
}

type boundedOutput struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *boundedOutput) Write(data []byte) (int, error) {
	if b.overflow || b.buf.Len()+len(data) > 4<<20 {
		b.overflow = true
		return len(data), nil
	}
	return b.buf.Write(data)
}
