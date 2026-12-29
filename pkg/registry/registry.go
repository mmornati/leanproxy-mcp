package registry

import (
	"context"

	"github.com/mmornati/leanproxy-mcp/pkg/errors"
	"github.com/mmornati/leanproxy-mcp/pkg/migrate"
)

type TransportType = migrate.TransportType

const (
	TransportStdio = migrate.TransportStdio
	TransportHTTP  = migrate.TransportHTTP
	TransportSSE   = migrate.TransportSSE
)

func contextToErr(ctx context.Context) error {
	if err := errors.ValidateContext(ctx); err != nil {
		return err
	}
	return nil
}
