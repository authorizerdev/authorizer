package graphql

import (
	"context"

	"github.com/authorizerdev/authorizer/internal/graph/model"
	"github.com/authorizerdev/authorizer/internal/metrics"
	"github.com/authorizerdev/authorizer/internal/service"
	"github.com/authorizerdev/authorizer/internal/utils"
)

// Logout delegates to the transport-agnostic service layer.
// Permissions: authenticated user.
func (g *graphqlProvider) Logout(ctx context.Context) (*model.Response, error) {
	gc, err := utils.GinContextFromContext(ctx)
	if err != nil {
		g.Log.Debug().Err(err).Msg("failed to get gin context")
		metrics.RecordSecurityEvent(metrics.SecurityEventGinContextMissing, "graphql")
		return nil, err
	}
	res, side, err := g.ServiceProvider.Logout(ctx, service.MetaFromGin(gc))
	if side != nil { // also set when the session could not be ended
		service.ApplyToGin(gc, side)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}
