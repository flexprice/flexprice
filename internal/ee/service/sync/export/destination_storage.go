package export

import (
	"context"

	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
)

// ResolveDestinationStorage returns a loaded connection's export storage and its owner-scoped ctx.
// A managed connection is pinned to the platform bucket and tenant prefix.
func ResolveDestinationStorage(ctx context.Context, resolver storage.Resolver, cfg *config.Configuration, conn *connection.Connection, jobCfg *types.S3JobConfig) (context.Context, storage.Storage, error) {
	if err := checkManagedDestination(ctx, cfg, conn, jobCfg); err != nil {
		return ctx, nil, err
	}

	scopedCtx := connection.WithOwner(ctx, conn)
	store, err := resolver.ForConnectionExport(scopedCtx, conn.ID, jobCfg)
	if err != nil {
		return ctx, nil, err
	}
	return scopedCtx, store, nil
}

// checkManagedDestination pins managed connections to their recorded bucket.
func checkManagedDestination(ctx context.Context, cfg *config.Configuration, conn *connection.Connection, jobCfg *types.S3JobConfig) error {
	if !conn.IsFlexpriceManagedStorage() {
		return nil
	}
	if cfg == nil {
		return ierr.NewError("managed export destination unavailable").Mark(ierr.ErrValidation)
	}

	bucket := conn.SyncConfig.Storage.Bucket
	if bucket == "" {
		bucket = cfg.FlexpriceS3Exports.Bucket
		if conn.ProviderType == types.SecretProviderGCS {
			bucket = cfg.FlexpriceGCSExports.Bucket
		}
	}

	inScope := storage.InManagedScope(types.GetTenantID(ctx), types.GetEnvironmentID(ctx), jobCfg.KeyPrefix)
	if bucket == "" || jobCfg.Bucket != bucket || !inScope {
		return ierr.NewError("managed export destination mismatch").
			WithHint("job config does not match the Flexprice export bucket or tenant prefix").
			Mark(ierr.ErrValidation)
	}
	return nil
}
