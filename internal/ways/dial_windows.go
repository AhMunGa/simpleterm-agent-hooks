package ways

import (
	"context"
	"errors"
	"net"
)

func dialGrok(context.Context, string) (net.Conn, error) { return nil, errors.New("not on Windows") }
