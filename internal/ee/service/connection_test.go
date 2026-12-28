package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/cache"
	"github.com/flexprice/flexprice/internal/config"
	"github.com/flexprice/flexprice/internal/domain/connection"
	"github.com/flexprice/flexprice/internal/domain/scheduledtask"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/integration"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/testutil"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

// newConnectionServiceWithRealFactoryForTest builds a connectionService wired with a real
// *integration.Factory (not nil), so the S3/GCS pre-persist validation path in
// validateStorageReachable actually runs instead of short-circuiting on a nil
// IntegrationFactory. Only connectionRepo, config and encryptionService are exercised by
// the storage-provider code path (GetStorageProviderForConnection / buildS3Storage /
// buildGCSStorage), so every other Factory dependency is safe to leave nil here.
func newConnectionServiceWithRealFactoryForTest(t *testing.T, cfg *config.Configuration) (ConnectionService, *testutil.InMemoryConnectionStore) {
	t.Helper()

	log := logger.NewNoopLogger()
	encSvc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	connRepo := testutil.NewInMemoryConnectionStore()

	factory := integration.NewFactory(
		cfg,
		log,
		connRepo,
		nil, // customerRepo
		nil, // subscriptionRepo
		nil, // planRepo
		nil, // invoiceRepo
		nil, // paymentRepo
		nil, // paymentMethodRepo
		nil, // priceRepo
		nil, // entityIntegrationMappingRepo
		nil, // meterRepo
		nil, // featureRepo
		encSvc,
		nil, // temporalSvc
		nil, // locker
		nil,
		nil,
	)

	params := ServiceParams{
		Logger:             log,
		Config:             cfg,
		ConnectionRepo:     connRepo,
		IntegrationFactory: factory,
		DB:                 testutil.NewMockPostgresClient(log),
		TenantRepo:         testutil.NewInMemoryTenantStore(),
		SettingsRepo:       testutil.NewInMemorySettingsStore(),
		RedisCache:         testutil.NewInMemoryRedis(),
	}

	return NewConnectionService(params, encSvc), connRepo
}

// newConnectionServiceForTest builds a connectionService with an in-memory connection
// repository, mirroring the minimal-ServiceParams fixture pattern used elsewhere in this
// package (see billing_commitment_test.go's newCommitmentCalculatorForTest).
func newConnectionServiceForTest(t *testing.T) (ConnectionService, *testutil.InMemoryConnectionStore) {
	t.Helper()

	log := logger.NewNoopLogger()
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	encSvc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	connRepo := testutil.NewInMemoryConnectionStore()

	params := ServiceParams{
		Logger:         log,
		Config:         cfg,
		ConnectionRepo: connRepo,
		DB:             testutil.NewMockPostgresClient(log),
		TenantRepo:     testutil.NewInMemoryTenantStore(),
		SettingsRepo:   testutil.NewInMemorySettingsStore(),
	}

	return NewConnectionService(params, encSvc), connRepo
}

// TestCreateConnection_SecondPublishedGCSConnection_Succeeds proves GCS connections are
// exempt from the "one published connection per provider per environment" rule, matching
// SecretProviderGCS's documented contract ("supports multiple connections per environment")
// in internal/types/secret.go — the same exemption S3 already has, since customers can have
// multiple GCS buckets, one connection per bucket.
func TestCreateConnection_SecondPublishedGCSConnection_Succeeds(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	cfg.FlexpriceGCSExports.Bucket = "flexprice-managed-gcs-bucket"

	svc, _ := newConnectionServiceForTestWithConfig(t, cfg)
	ctx := testutil.SetupContext()

	req1 := dto.CreateConnectionRequest{
		Name:         "GCS Connection 1",
		ProviderType: types.SecretProviderGCS,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				IsFlexpriceManaged: true,
			},
		},
	}
	resp1, err := svc.CreateConnection(ctx, req1)
	require.NoError(t, err)
	require.NotNil(t, resp1)

	req2 := dto.CreateConnectionRequest{
		Name:         "GCS Connection 2",
		ProviderType: types.SecretProviderGCS,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				IsFlexpriceManaged: true,
			},
		},
	}
	resp2, err := svc.CreateConnection(ctx, req2)
	require.NoError(t, err, "a second published GCS connection in the same tenant/environment must be allowed")
	require.NotNil(t, resp2)
	require.NotEqual(t, resp1.ID, resp2.ID)
}

// newConnectionServiceForTestWithConfig is like newConnectionServiceForTest but lets the
// caller supply a pre-populated config (e.g. FlexpriceS3Exports), needed for managed-S3
// creation tests.
func newConnectionServiceForTestWithConfig(t *testing.T, cfg *config.Configuration) (ConnectionService, *testutil.InMemoryConnectionStore) {
	t.Helper()

	log := logger.NewNoopLogger()
	encSvc, err := security.NewEncryptionService(cfg, log)
	require.NoError(t, err)

	connRepo := testutil.NewInMemoryConnectionStore()

	params := ServiceParams{
		Logger:         log,
		Config:         cfg,
		ConnectionRepo: connRepo,
		DB:             testutil.NewMockPostgresClient(log),
		TenantRepo:     testutil.NewInMemoryTenantStore(),
		SettingsRepo:   testutil.NewInMemorySettingsStore(),
	}

	return NewConnectionService(params, encSvc), connRepo
}

// TestCreateConnection_FlexpriceManagedS3_Ambient_SucceedsAndPersistsNoCredentials proves
// the fix: a managed S3 connection with no static platform keys configured (ambient credential
// source) must succeed at creation time and must NOT have any credentials injected into
// EncryptedSecretData.S3 — credentials are resolved at runtime from platform config, not stored
// on the connection row.
func TestCreateConnection_FlexpriceManagedS3_Ambient_SucceedsAndPersistsNoCredentials(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	cfg.FlexpriceS3Exports.Bucket = "flexprice-managed-bucket"
	cfg.FlexpriceS3Exports.Region = "ap-south-1"
	cfg.FlexpriceS3Exports.CredentialSource = config.CredentialSourceAmbient
	// Deliberately no AWSAccessKeyID / AWSSecretAccessKey configured.

	svc, connRepo := newConnectionServiceForTestWithConfig(t, cfg)
	ctx := testutil.SetupContext()

	req := dto.CreateConnectionRequest{
		Name:         "Managed S3 Connection",
		ProviderType: types.SecretProviderS3,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				IsFlexpriceManaged: true,
			},
		},
	}

	resp, err := svc.CreateConnection(ctx, req)
	require.NoError(t, err, "ambient managed S3 creation must succeed with no static platform keys configured")
	require.NotNil(t, resp)

	stored, err := connRepo.Get(ctx, resp.ID)
	require.NoError(t, err)
	require.Nil(t, stored.EncryptedSecretData.S3,
		"managed S3 connection must not persist any credential snapshot")
}

// TestCreateConnection_FlexpriceManagedS3_MissingBucket_Fails proves creation still fails
// loudly when the platform's managed-S3 config is not usable at all (e.g. missing bucket),
// mirroring the equivalent managed-GCS guard.
func TestCreateConnection_FlexpriceManagedS3_MissingBucket_Fails(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	// No FlexpriceS3Exports configured at all.

	svc, _ := newConnectionServiceForTestWithConfig(t, cfg)
	ctx := testutil.SetupContext()

	req := dto.CreateConnectionRequest{
		Name:         "Managed S3 Connection",
		ProviderType: types.SecretProviderS3,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				IsFlexpriceManaged: true,
			},
		},
	}

	resp, err := svc.CreateConnection(ctx, req)
	require.Error(t, err)
	require.Nil(t, resp)
}

// TestCreateConnection_FlexpriceManagedS3_Static_SetsBucketRegionAndKeyPrefix proves the
// static-credential-source path still sets bucket/region/key_prefix from platform config,
// matching the previous (pre-fix) behavior for these three fields — only credential injection
// was removed.
func TestCreateConnection_FlexpriceManagedS3_Static_SetsBucketRegionAndKeyPrefix(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	cfg.FlexpriceS3Exports.Bucket = "flexprice-managed-bucket"
	cfg.FlexpriceS3Exports.Region = "ap-south-1"
	cfg.FlexpriceS3Exports.AWSAccessKeyID = "AKIAPLATFORMKEY"
	cfg.FlexpriceS3Exports.AWSSecretAccessKey = "platform-secret"

	svc, connRepo := newConnectionServiceForTestWithConfig(t, cfg)
	ctx := testutil.SetupContext()

	req := dto.CreateConnectionRequest{
		Name:         "Managed S3 Connection",
		ProviderType: types.SecretProviderS3,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				IsFlexpriceManaged: true,
			},
		},
	}

	resp, err := svc.CreateConnection(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)
	require.NotNil(t, resp.SyncConfig)
	require.NotNil(t, resp.SyncConfig.Storage)
	require.Equal(t, "flexprice-managed-bucket", resp.SyncConfig.Storage.Bucket)
	require.Equal(t, "ap-south-1", resp.SyncConfig.Storage.Region)
	require.NotEmpty(t, resp.SyncConfig.Storage.KeyPrefix)

	stored, err := connRepo.Get(ctx, resp.ID)
	require.NoError(t, err)
	require.Nil(t, stored.EncryptedSecretData.S3,
		"managed S3 connection must not persist a credential snapshot even under the static credential source")
}

// TestCreateConnection_SecondPublishedStripeConnection_Fails is a control case confirming
// the uniqueness rule still applies to providers that are NOT exempted (e.g. Stripe),
// so the GCS exemption above is scoped correctly and doesn't accidentally disable the rule
// for everyone.
func TestCreateConnection_SecondPublishedStripeConnection_Fails(t *testing.T) {
	svc, _ := newConnectionServiceForTest(t)
	ctx := testutil.SetupContext()

	req1 := dto.CreateConnectionRequest{
		Name:         "Stripe Connection 1",
		ProviderType: types.SecretProviderStripe,
		EncryptedSecretData: types.ConnectionMetadata{
			Stripe: &types.StripeConnectionMetadata{
				PublishableKey: "pk_test_1",
				SecretKey:      "sk_test_1",
			},
		},
	}
	_, err := svc.CreateConnection(ctx, req1)
	require.NoError(t, err)

	req2 := dto.CreateConnectionRequest{
		Name:         "Stripe Connection 2",
		ProviderType: types.SecretProviderStripe,
		EncryptedSecretData: types.ConnectionMetadata{
			Stripe: &types.StripeConnectionMetadata{
				PublishableKey: "pk_test_2",
				SecretKey:      "sk_test_2",
			},
		},
	}
	_, err = svc.CreateConnection(ctx, req2)
	require.Error(t, err)
	require.True(t, ierr.IsAlreadyExists(err), "expected already-exists error, got: %v", err)
}

// TestCreateConnection_NilIntegrationFactory_StorageConnectionStillCreated proves the
// post-create storage validation block (added to wire ValidateConnection into
// CreateConnection) does not panic when the service is constructed without an
// IntegrationFactory — some test/bootstrap paths do this, mirroring the existing
// QuickBooks post-create block's own nil guard.
func TestCreateConnection_NilIntegrationFactory_StorageConnectionStillCreated(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	cfg.FlexpriceGCSExports.Bucket = "flexprice-managed-gcs-bucket"

	svc, connRepo := newConnectionServiceForTestWithConfig(t, cfg)
	ctx := testutil.SetupContext()

	req := dto.CreateConnectionRequest{
		Name:         "Managed GCS Connection",
		ProviderType: types.SecretProviderGCS,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				IsFlexpriceManaged: true,
			},
		},
	}

	resp, err := svc.CreateConnection(ctx, req)
	require.NoError(t, err, "nil IntegrationFactory must not panic or block storage connection creation")
	require.NotNil(t, resp)

	stored, err := connRepo.Get(ctx, resp.ID)
	require.NoError(t, err)
	require.Equal(t, resp.ID, stored.ID)
}

func TestCreateConnection_QuickBooksMetadataValidation(t *testing.T) {
	tests := []struct {
		name    string
		md      types.QuickBooksConnectionMetadata
		wantErr bool
	}{
		{"valid", types.QuickBooksConnectionMetadata{ClientID: "c", ClientSecret: "s", RealmID: "9130350000000000", Environment: "sandbox"}, false},
		{"bad realm", types.QuickBooksConnectionMetadata{ClientID: "c", ClientSecret: "s", RealmID: "../x", Environment: "sandbox"}, true},
		{"bad environment", types.QuickBooksConnectionMetadata{ClientID: "c", ClientSecret: "s", RealmID: "123", Environment: "staging"}, true},
		{"missing client id", types.QuickBooksConnectionMetadata{ClientSecret: "s", RealmID: "123", Environment: "sandbox"}, true},
		{"missing client secret", types.QuickBooksConnectionMetadata{ClientID: "c", RealmID: "123", Environment: "sandbox"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc, connRepo := newConnectionServiceForTest(t)
			ctx := testutil.SetupContext()
			md := tt.md
			resp, err := svc.CreateConnection(ctx, dto.CreateConnectionRequest{
				Name:                "QuickBooks",
				ProviderType:        types.SecretProviderQuickBooks,
				EncryptedSecretData: types.ConnectionMetadata{QuickBooks: &md},
			})
			if tt.wantErr {
				require.Error(t, err)
				require.True(t, ierr.IsValidation(err))
				require.Nil(t, resp)
				return
			}
			require.NoError(t, err)
			stored, err := connRepo.Get(ctx, resp.ID)
			require.NoError(t, err)
			require.Equal(t, resp.ID, stored.ID)
		})
	}
}

// TestCreateConnection_NonStorageProvider_NoValidationAttempted proves the new
// post-create validation block only triggers for S3/GCS providers: a Stripe connection
// created with a nil IntegrationFactory must succeed exactly as before, confirming the
// new code path is correctly scoped and doesn't touch unrelated provider types.
func TestCreateConnection_NonStorageProvider_NoValidationAttempted(t *testing.T) {
	svc, connRepo := newConnectionServiceForTest(t)
	ctx := testutil.SetupContext()

	req := dto.CreateConnectionRequest{
		Name:         "Stripe Connection",
		ProviderType: types.SecretProviderStripe,
		EncryptedSecretData: types.ConnectionMetadata{
			Stripe: &types.StripeConnectionMetadata{
				PublishableKey: "pk_test_1",
				SecretKey:      "sk_test_1",
			},
		},
	}

	resp, err := svc.CreateConnection(ctx, req)
	require.NoError(t, err)
	require.NotNil(t, resp)

	stored, err := connRepo.Get(ctx, resp.ID)
	require.NoError(t, err)
	require.Equal(t, resp.ID, stored.ID)
}

// --- Pre-persist storage validation tests (validateStorageReachable) ---
//
// These exercise the moved validation with a REAL *integration.Factory (see
// newConnectionServiceWithRealFactoryForTest), not a nil one, which is what the previous
// task could not do because ServiceParams.IntegrationFactory is a concrete *integration.Factory
// with no fake/mock seam.
//
// The deterministic, network-free failure lever available without new plumbing is the
// empty-credential guard inside Factory.buildS3Storage/buildGCSStorage (see
// internal/integration/factory.go): both return a validation error before ever constructing
// an s3backend/gcsbackend client when the connection's decrypted credentials are empty. This
// is enough to prove the create/update-before-persist behavior end-to-end.
//
// What is NOT covered here, and why: a true "credentials are valid but bucket does not exist /
// is unreachable" scenario requires ValidateConnection to make a real network call
// (gcsbackend.client.ValidateConnection calls c.gcs.Bucket(...).Attrs(ctx); s3backend is
// analogous). internal/storage/{s3backend,gcsbackend}/client_test.go fake this via
// httptest + Config.EndpointURL, but Config.EndpointURL is a backend-package-only field —
// internal/integration/factory.go's buildS3Storage/buildGCSStorage never set EndpointURL on
// the s3backend.Config/gcsbackend.Config they construct (confirmed: no EndpointURL reference
// anywhere in factory.go), and config.Configuration exposes no such override either. So a real
// *integration.Factory in this package cannot be pointed at a fake httptest bucket today.
// Reaching that scenario would require adding an EndpointURL passthrough from
// config.Configuration (or the connection's SyncConfig) through buildS3Storage/buildGCSStorage
// to s3backend.Config/gcsbackend.Config — genuinely new plumbing, which this task's brief
// explicitly says not to add. Also note UpdateConnection has no S3/GCS branch in its
// EncryptedSecretData merge logic at all (only QuickBooks/ZohoBooks/Whop are merged), so an
// update cannot even change stored credentials to something bad — only SyncConfig fields
// (e.g. bucket name) are updatable for S3/GCS today, and StorageExportConfig.Validate()
// requires Bucket to be non-empty for non-managed connections, so it cannot be blanked out
// either. This is reported rather than faked.

// TestCreateConnection_S3EmptyCredentials_FailsBeforePersistAndNoRowIsWritten proves the core
// regression this task is about on the create path: a storage connection whose credentials
// fail validation must error out AND must never be written to the repository (no row exists
// afterward, and no delete-after-create rollback path runs since nothing was ever persisted).
func TestCreateConnection_S3EmptyCredentials_FailsBeforePersistAndNoRowIsWritten(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	svc, connRepo := newConnectionServiceWithRealFactoryForTest(t, cfg)
	ctx := testutil.SetupContext()

	req := dto.CreateConnectionRequest{
		Name:         "Customer S3 Connection",
		ProviderType: types.SecretProviderS3,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				Bucket: "customer-bucket",
				Region: "us-east-1",
			},
		},
		EncryptedSecretData: types.ConnectionMetadata{
			S3: &types.S3ConnectionMetadata{
				AWSAccessKeyID:     "",
				AWSSecretAccessKey: "",
			},
		},
	}

	resp, err := svc.CreateConnection(ctx, req)
	require.Error(t, err, "empty S3 credentials must fail validation before the row is persisted")
	require.Nil(t, resp)

	all, err := connRepo.List(ctx, &types.ConnectionFilter{ProviderType: types.SecretProviderS3})
	require.NoError(t, err)
	require.Empty(t, all, "no S3 connection row must be persisted when pre-create validation fails")
}

// TestCreateConnection_GCSCustomer_FailsBeforePersistAndNoRowIsWritten is the GCS
// counterpart to the S3 test above: GCS BYOB (customer service-account-JSON connections) is
// out of scope, so a non-managed GCS connection must fail pre-persist validation regardless
// of credentials.
func TestCreateConnection_GCSCustomer_FailsBeforePersistAndNoRowIsWritten(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	svc, connRepo := newConnectionServiceWithRealFactoryForTest(t, cfg)
	ctx := testutil.SetupContext()

	req := dto.CreateConnectionRequest{
		Name:         "Customer GCS Connection",
		ProviderType: types.SecretProviderGCS,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				Bucket: "customer-bucket",
			},
		},
	}

	resp, err := svc.CreateConnection(ctx, req)
	require.Error(t, err, "GCS BYOB connections must fail validation before the row is persisted")
	require.Nil(t, resp)

	all, err := connRepo.List(ctx, &types.ConnectionFilter{ProviderType: types.SecretProviderGCS})
	require.NoError(t, err)
	require.Empty(t, all, "no GCS connection row must be persisted when pre-create validation fails")
}

// TestUpdateConnection_S3EmptyCredentials_FailsBeforePersistAndStoredBucketUnchanged is the
// key regression test for the update path: an existing S3 connection (seeded directly into the
// repo with empty/invalid credentials, bypassing CreateConnection's own validation, since a
// real network-reachable bucket is not available here — see the file-level comment) gets a
// bucket-changing update. validateStorageReachable must reject it before ConnectionRepo.Update
// runs, and the previously-stored SyncConfig (bucket) must be exactly what it was before the
// update attempt — proving no partial/bad write landed.
func TestUpdateConnection_S3EmptyCredentials_FailsBeforePersistAndStoredBucketUnchanged(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	svc, connRepo := newConnectionServiceWithRealFactoryForTest(t, cfg)
	ctx := testutil.SetupContext()

	existing := &connection.Connection{
		ID:            "conn_s3_existing",
		EnvironmentID: types.GetEnvironmentID(ctx),
		Name:          "Customer S3 Connection",
		ProviderType:  types.SecretProviderS3,
		BaseModel: types.BaseModel{
			TenantID: types.GetTenantID(ctx),
			Status:   types.StatusPublished,
		},
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				Bucket: "original-bucket",
				Region: "us-east-1",
			},
		},
		EncryptedSecretData: types.ConnectionMetadata{
			S3: &types.S3ConnectionMetadata{
				AWSAccessKeyID:     "",
				AWSSecretAccessKey: "",
			},
		},
	}
	require.NoError(t, connRepo.Create(ctx, existing))

	updateReq := dto.UpdateConnectionRequest{
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				Bucket: "attacker-controlled-bucket",
				Region: "us-east-1",
			},
		},
	}

	updated, err := svc.UpdateConnection(ctx, existing.ID, updateReq)
	require.Error(t, err, "empty S3 credentials must fail validation before the update is persisted")
	require.Nil(t, updated)

	stored, err := connRepo.Get(ctx, existing.ID)
	require.NoError(t, err)
	require.Equal(t, "original-bucket", stored.SyncConfig.Storage.Bucket,
		"the bad bucket must never be persisted; the original config must remain untouched")
}

// TestUpdateConnection_NonStorageProvider_Unaffected proves the update-path validation is
// scoped identically to create: a non-storage provider (Stripe) with a real IntegrationFactory
// wired in must update successfully without ever attempting storage validation.
func TestUpdateConnection_NonStorageProvider_Unaffected(t *testing.T) {
	cfg := &config.Configuration{
		Secrets: config.SecretsConfig{
			EncryptionKey: "test-encryption-key-for-unit-tests-only",
		},
	}
	svc, connRepo := newConnectionServiceWithRealFactoryForTest(t, cfg)
	ctx := testutil.SetupContext()

	created, err := svc.CreateConnection(ctx, dto.CreateConnectionRequest{
		Name:         "Stripe Connection",
		ProviderType: types.SecretProviderStripe,
		EncryptedSecretData: types.ConnectionMetadata{
			Stripe: &types.StripeConnectionMetadata{
				PublishableKey: "pk_test_1",
				SecretKey:      "sk_test_1",
			},
		},
	})
	require.NoError(t, err)

	updated, err := svc.UpdateConnection(ctx, created.ID, dto.UpdateConnectionRequest{
		Name: "Stripe Connection Renamed",
	})
	require.NoError(t, err, "non-storage provider update must not attempt storage validation")
	require.NotNil(t, updated)
	require.Equal(t, "Stripe Connection Renamed", updated.Name)

	stored, err := connRepo.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, "Stripe Connection Renamed", stored.Name)
}

// TestUpdateConnection_NilIntegrationFactory_StillSucceeds proves an update to an S3
// connection with a nil IntegrationFactory (the pre-existing service construction used
// throughout the rest of this file) still succeeds, mirroring the equivalent create-path test.
func TestUpdateConnection_NilIntegrationFactory_StillSucceeds(t *testing.T) {
	svc, connRepo := newConnectionServiceForTest(t)
	ctx := testutil.SetupContext()

	created, err := svc.CreateConnection(ctx, dto.CreateConnectionRequest{
		Name:         "Customer S3 Connection",
		ProviderType: types.SecretProviderS3,
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				Bucket: "original-bucket",
				Region: "us-east-1",
			},
		},
		EncryptedSecretData: types.ConnectionMetadata{
			S3: &types.S3ConnectionMetadata{
				AWSAccessKeyID:     "AKIAEXAMPLE",
				AWSSecretAccessKey: "secretexample",
			},
		},
	})
	require.NoError(t, err, "nil IntegrationFactory must not block create")

	updated, err := svc.UpdateConnection(ctx, created.ID, dto.UpdateConnectionRequest{
		SyncConfig: &types.SyncConfig{
			Storage: &types.StorageExportConfig{
				Bucket: "updated-bucket",
				Region: "us-east-1",
			},
		},
	})
	require.NoError(t, err, "nil IntegrationFactory must not block update")
	require.NotNil(t, updated)

	stored, err := connRepo.Get(ctx, created.ID)
	require.NoError(t, err)
	require.Equal(t, "updated-bucket", stored.SyncConfig.Storage.Bucket)
}

func TestUpdateConnection_StripeSecrets_MergesProvidedKeys(t *testing.T) {
	svc, repo := newConnectionServiceForTest(t)
	ctx := testutil.SetupContext()

	created, err := svc.CreateConnection(ctx, dto.CreateConnectionRequest{
		Name:         "Stripe",
		ProviderType: types.SecretProviderStripe,
		EncryptedSecretData: types.ConnectionMetadata{
			Stripe: &types.StripeConnectionMetadata{
				PublishableKey: "pk_test_1",
				SecretKey:      "sk_test_1",
				WebhookSecret:  "whsec_1",
			},
		},
	})
	require.NoError(t, err)

	_, err = svc.UpdateConnection(ctx, created.ID, dto.UpdateConnectionRequest{
		EncryptedSecretData: &types.ConnectionMetadata{
			Stripe: &types.StripeConnectionMetadata{WebhookSecret: "whsec_2", AccountID: "acct_2"},
		},
	})
	require.NoError(t, err)

	encSvc, err := security.NewEncryptionService(&config.Configuration{
		Secrets: config.SecretsConfig{EncryptionKey: "test-encryption-key-for-unit-tests-only"},
	}, logger.NewNoopLogger())
	require.NoError(t, err)

	stored, err := repo.Get(ctx, created.ID)
	require.NoError(t, err)
	decrypt := func(v string) string {
		plain, err := encSvc.Decrypt(v)
		require.NoError(t, err)
		return plain
	}
	require.Equal(t, "whsec_2", decrypt(stored.EncryptedSecretData.Stripe.WebhookSecret))
	require.Equal(t, "sk_test_1", decrypt(stored.EncryptedSecretData.Stripe.SecretKey))
	require.Equal(t, "pk_test_1", decrypt(stored.EncryptedSecretData.Stripe.PublishableKey))
	require.Equal(t, "acct_2", stored.EncryptedSecretData.Stripe.AccountID)
}

func TestUpdateConnection_StripeSecrets_RejectedForOtherProviders(t *testing.T) {
	svc, _ := newConnectionServiceForTest(t)
	ctx := testutil.SetupContext()

	created, err := svc.CreateConnection(ctx, dto.CreateConnectionRequest{
		Name:         "Chargebee",
		ProviderType: types.SecretProviderChargebee,
		EncryptedSecretData: types.ConnectionMetadata{
			Chargebee: &types.ChargebeeConnectionMetadata{Site: "acme", APIKey: "key", WebhookUsername: "u", WebhookPassword: "p"},
		},
	})
	require.NoError(t, err)

	_, err = svc.UpdateConnection(ctx, created.ID, dto.UpdateConnectionRequest{
		EncryptedSecretData: &types.ConnectionMetadata{
			Stripe: &types.StripeConnectionMetadata{WebhookSecret: "whsec_2"},
		},
	})
	require.True(t, ierr.IsValidation(err), "expected validation error, got: %v", err)
}

func TestUpdateConnection_S3KeyRotation(t *testing.T) {
	svc, connRepo := newConnectionServiceForTest(t)
	ctx := testutil.SetupContext()
	encSvc, err := security.NewEncryptionService(&config.Configuration{
		Secrets: config.SecretsConfig{EncryptionKey: "test-encryption-key-for-unit-tests-only"},
	}, logger.NewNoopLogger())
	require.NoError(t, err)
	decrypt := func(v string) string {
		out, err := encSvc.Decrypt(v)
		require.NoError(t, err)
		return out
	}

	s3Conn, err := svc.CreateConnection(ctx, dto.CreateConnectionRequest{
		Name:         "Customer S3",
		ProviderType: types.SecretProviderS3,
		SyncConfig:   &types.SyncConfig{Storage: &types.StorageExportConfig{Bucket: "bucket", Region: "ap-south-1"}},
		EncryptedSecretData: types.ConnectionMetadata{
			S3: &types.S3ConnectionMetadata{AWSAccessKeyID: "AKIAOLD", AWSSecretAccessKey: "old-secret", AWSSessionToken: "old-token"},
		},
	})
	require.NoError(t, err)

	t.Run("keys are rotated, an omitted session token is cleared and the bucket is kept", func(t *testing.T) {
		_, err := svc.UpdateConnection(ctx, s3Conn.ID, dto.UpdateConnectionRequest{
			EncryptedSecretData: &types.ConnectionMetadata{
				S3: &types.S3ConnectionMetadata{AWSAccessKeyID: "AKIANEW", AWSSecretAccessKey: "new-secret"},
			},
		})
		require.NoError(t, err)

		stored, err := connRepo.Get(ctx, s3Conn.ID)
		require.NoError(t, err)
		require.Equal(t, "AKIANEW", decrypt(stored.EncryptedSecretData.S3.AWSAccessKeyID))
		require.Equal(t, "new-secret", decrypt(stored.EncryptedSecretData.S3.AWSSecretAccessKey))
		require.Empty(t, stored.EncryptedSecretData.S3.AWSSessionToken)
		require.Equal(t, "bucket", stored.SyncConfig.Storage.Bucket)
	})

	t.Run("a key without its secret is rejected", func(t *testing.T) {
		_, err := svc.UpdateConnection(ctx, s3Conn.ID, dto.UpdateConnectionRequest{
			EncryptedSecretData: &types.ConnectionMetadata{S3: &types.S3ConnectionMetadata{AWSAccessKeyID: "AKIA"}},
		})
		require.True(t, ierr.IsValidation(err), "expected validation error, got: %v", err)
	})

	t.Run("s3 secrets on another provider are rejected", func(t *testing.T) {
		stripeConn, err := svc.CreateConnection(ctx, dto.CreateConnectionRequest{
			Name:         "Stripe",
			ProviderType: types.SecretProviderStripe,
			EncryptedSecretData: types.ConnectionMetadata{
				Stripe: &types.StripeConnectionMetadata{PublishableKey: "pk", SecretKey: "sk", WebhookSecret: "wh"},
			},
		})
		require.NoError(t, err)
		_, err = svc.UpdateConnection(ctx, stripeConn.ID, dto.UpdateConnectionRequest{
			EncryptedSecretData: &types.ConnectionMetadata{
				S3: &types.S3ConnectionMetadata{AWSAccessKeyID: "AKIA", AWSSecretAccessKey: "secret"},
			},
		})
		require.True(t, ierr.IsValidation(err), "expected validation error, got: %v", err)
	})

	t.Run("no-op update does not bump updated_at", func(t *testing.T) {
		before, err := connRepo.Get(ctx, s3Conn.ID)
		require.NoError(t, err)

		_, err = svc.UpdateConnection(ctx, s3Conn.ID, dto.UpdateConnectionRequest{
			Name:       before.Name,
			SyncConfig: before.SyncConfig,
		})
		require.NoError(t, err)

		after, err := connRepo.Get(ctx, s3Conn.ID)
		require.NoError(t, err)
		require.Equal(t, before.UpdatedAt, after.UpdatedAt)
	})
}

func removeConnectionRow(destinations []types.ExportDestination) *scheduledtask.ScheduledTask {
	row := scheduledRow(nil)
	row.ConnectionID = "c1"
	row.Destinations = destinations
	return row
}

func reenabledRow(dest types.ExportDestination) *scheduledtask.ScheduledTask {
	row := removeConnectionRow([]types.ExportDestination{dest})
	row.Enabled = true
	return row
}

func TestDeleteConnection_RemoveConnection(t *testing.T) {
	c1 := types.ExportDestination{ConnectionID: "c1"}
	c2 := types.ExportDestination{ConnectionID: "c2"}
	manual := removeConnectionRow([]types.ExportDestination{c1})
	manual.Interval = types.ScheduledTaskIntervalManual

	tests := []struct {
		name          string
		row           *scheduledtask.ScheduledTask
		pauseErr      error
		settingsErr   error
		wantErr       bool
		wantUntouched bool
		wantDests     []types.ExportDestination
		wantConn      string
		wantOrphaned  bool
		wantPaused    bool
		afterSave     *scheduledtask.ScheduledTask
	}{
		{name: "keeps other destinations", row: removeConnectionRow([]types.ExportDestination{c1, c2}), wantDests: []types.ExportDestination{c2}, wantConn: "c2"},
		{name: "last destination orphans", row: removeConnectionRow([]types.ExportDestination{c1}), wantDests: []types.ExportDestination{}, wantConn: "c1", wantOrphaned: true, wantPaused: true},
		{name: "retry pauses export orphaned earlier", row: removeConnectionRow([]types.ExportDestination{}), wantDests: []types.ExportDestination{}, wantConn: "c1", wantOrphaned: true, wantPaused: true},
		{name: "legacy export orphans", row: removeConnectionRow(nil), wantDests: []types.ExportDestination{}, wantConn: "c1", wantOrphaned: true, wantPaused: true},
		{name: "newer enable is not paused", row: removeConnectionRow([]types.ExportDestination{c1}), afterSave: reenabledRow(c2), wantDests: []types.ExportDestination{}, wantConn: "c1", wantOrphaned: true},
		{name: "manual export skips scheduler", row: manual, wantDests: []types.ExportDestination{}, wantConn: "c1", wantOrphaned: true},
		{name: "already detached is left alone", row: removeConnectionRow([]types.ExportDestination{c2}), wantUntouched: true},
		{name: "pause failure after save", row: removeConnectionRow([]types.ExportDestination{c1}), pauseErr: errBoom, wantErr: true, wantDests: []types.ExportDestination{}, wantConn: "c1", wantOrphaned: true},
		{name: "failed save never pauses", row: removeConnectionRow([]types.ExportDestination{c1}), settingsErr: errBoom, wantErr: true, wantDests: []types.ExportDestination{}, wantConn: "c1", wantOrphaned: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := &exportRepoFake{task: tt.row, byConn: []*scheduledtask.ScheduledTask{tt.row}, settingsErr: tt.settingsErr, afterSave: tt.afterSave}
			handle := &exportHandleFake{pauseErr: tt.pauseErr}
			s := newExportService(repo, &exportTemporalFake{handle: handle})

			err := s.RemoveConnection(exportCtx(), "c1")

			require.Empty(t, repo.updates, "export must not be archived")
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			if tt.wantUntouched {
				require.Nil(t, repo.settings)
				require.False(t, handle.paused)
				return
			}
			require.NotNil(t, repo.settings)
			require.Equal(t, tt.wantDests, repo.settings.Destinations)
			require.Equal(t, tt.wantConn, repo.settings.ConnectionID)
			require.Equal(t, tt.wantOrphaned, repo.settings.IsOrphaned())
			require.Equal(t, !tt.wantOrphaned, repo.settings.Enabled)
			require.Equal(t, types.StatusPublished, repo.settings.Status)
			require.Equal(t, tt.wantPaused, handle.paused)
		})
	}
}

// A mailbox's address and grant come from its provider's sign-in, so the generic update refuses it, and only a
// super_admin may delete it.
func TestMailboxConnectionIsNotChangedThroughTheGenericRoutes(t *testing.T) {
	svc, connRepo := newConnectionServiceForTest(t)
	ctx := testutil.SetupContext()
	created := &connection.Connection{
		ID: types.GenerateUUIDWithPrefix("conn"), Name: "AR mailbox", ProviderType: types.SecretProviderNylas,
		EnvironmentID:       types.GetEnvironmentID(ctx),
		EncryptedSecretData: types.ConnectionMetadata{Nylas: &types.NylasConnectionMetadata{GrantID: "grant-1"}},
		Metadata:            map[string]interface{}{"email_address": "ar@flex.test"},
		BaseModel:           types.GetDefaultBaseModel(ctx),
	}
	require.NoError(t, connRepo.Create(ctx, created))

	_, err := svc.UpdateConnection(ctx, created.ID, dto.UpdateConnectionRequest{
		Metadata: map[string]interface{}{"email_address": "someone@else.test"},
	})
	require.True(t, ierr.IsValidation(err), "update refused: %v", err)
	require.True(t, ierr.IsPermissionDenied(svc.DeleteConnection(ctx, created.ID)), "delete refused to a non super_admin")

	stored, err := connRepo.Get(ctx, created.ID)
	require.NoError(t, err, "still connected")
	require.Equal(t, "ar@flex.test", stored.Metadata["email_address"], "address unchanged")
}

// fakeAWSMarketplaceSTS points the AWS SDK's ambient chain at an in-process STS and records the
// ExternalId each AssumeRole call carries, so the create path runs end to end without AWS.
func fakeAWSMarketplaceSTS(t *testing.T) *[]string {
	t.Helper()

	var externalIDs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		externalIDs = append(externalIDs, r.PostForm.Get("ExternalId"))

		w.Header().Set("Content-Type", "text/xml")
		_, _ = w.Write([]byte(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <Credentials>
      <AccessKeyId>ASIATEST</AccessKeyId>
      <SecretAccessKey>secret</SecretAccessKey>
      <SessionToken>token</SessionToken>
      <Expiration>2099-01-01T00:00:00Z</Expiration>
    </Credentials>
  </AssumeRoleResult>
</AssumeRoleResponse>`))
	}))
	t.Cleanup(srv.Close)

	t.Setenv("AWS_ENDPOINT_URL_STS", srv.URL)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIATEST")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/missing-config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/missing-credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	return &externalIDs
}

// issuedValuesRedis models a Redis whose reads fail.
type issuedValuesRedis struct {
	cache.RedisCache
	readFails bool
}

func (r *issuedValuesRedis) ForceCacheGetWithError(ctx context.Context, key string) (interface{}, bool, error) {
	if r.readFails {
		return nil, false, errors.New("dial tcp: connection refused")
	}
	return r.RedisCache.ForceCacheGetWithError(ctx, key)
}

func TestCreateConnection_AWSMarketplace_UsesIssuedExternalID(t *testing.T) {
	tests := []struct {
		name              string
		openSetup         bool
		requestExternalID string
		readFailsOnCreate bool
		alreadyCreated    bool
		wantErr           func(error) bool
	}{
		{name: "another tenant's external id in the request is replaced by the issued one", openSetup: true, requestExternalID: "attacker-chosen-id"},
		{name: "a request without an external id gets the issued one", openSetup: true},
		{name: "create without an issued external id is rejected before assuming the role", openSetup: false, wantErr: ierr.IsValidation},
		{name: "a redis read failure on create is a system error, not an expired setup", openSetup: true, readFailsOnCreate: true, wantErr: ierr.IsSystem},
		{name: "retrying a create that already succeeded says the connection exists, not that setup expired", openSetup: true, alreadyCreated: true, wantErr: ierr.IsAlreadyExists},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stsExternalIDs := fakeAWSMarketplaceSTS(t)

			cfg := &config.Configuration{
				Secrets: config.SecretsConfig{EncryptionKey: "test-encryption-key-for-unit-tests-only"},
			}
			cfg.Marketplace.AWS = config.AWSMarketplaceConfig{Region: "us-east-1", CredentialSource: config.CredentialSourceAmbient}
			svc, connRepo := newConnectionServiceWithRealFactoryForTest(t, cfg)
			redis := &issuedValuesRedis{RedisCache: testutil.NewInMemoryRedis()}
			svc.(*connectionService).RedisCache = redis
			ctx := testutil.SetupContext()

			issuedExternalID := ""
			if tt.openSetup {
				setup, err := svc.SetupConnection(ctx, dto.ConnectionSetupRequest{ProviderType: types.SecretProviderAWSMarketplace})
				require.NoError(t, err)
				reopened, err := svc.SetupConnection(ctx, dto.ConnectionSetupRequest{ProviderType: types.SecretProviderAWSMarketplace})
				require.NoError(t, err)
				require.Equal(t, setup.AWSMarketplace.ExternalID, reopened.AWSMarketplace.ExternalID, "reopening setup must not change the id the tenant already pasted")
				issuedExternalID = setup.AWSMarketplace.ExternalID
				require.Regexp(t, `^[0-9a-f]{64}$`, issuedExternalID, "the external id must be an issued key, not one derived from tenant and environment ids")
			}

			createRequest := func() dto.CreateConnectionRequest {
				return dto.CreateConnectionRequest{
					Name:         "AWS Marketplace",
					ProviderType: types.SecretProviderAWSMarketplace,
					EncryptedSecretData: types.ConnectionMetadata{
						AWSMarketplace: &types.AWSMarketplaceConnectionSecrets{
							RoleArn:    "arn:aws:iam::123456789012:role/flexprice-marketplace-role",
							ExternalID: tt.requestExternalID,
						},
					},
					SyncConfig: &types.SyncConfig{AWSMarketplace: &types.AWSMarketplaceSyncConfig{Region: "us-east-1"}},
				}
			}
			if tt.alreadyCreated {
				_, err := svc.CreateConnection(ctx, createRequest())
				require.NoError(t, err)
			}

			stsCallsBefore := len(*stsExternalIDs)
			redis.readFails = tt.readFailsOnCreate
			resp, err := svc.CreateConnection(ctx, createRequest())
			if tt.wantErr != nil {
				require.True(t, tt.wantErr(err), "got %v", err)
				require.Len(t, *stsExternalIDs, stsCallsBefore, "a rejected create must not assume the role")
				return
			}
			require.NoError(t, err)
			require.Equal(t, []string{issuedExternalID}, *stsExternalIDs, "verification must assume the role with the issued external id")

			stored, err := connRepo.Get(ctx, resp.ID)
			require.NoError(t, err)
			encSvc, err := security.NewEncryptionService(cfg, logger.NewNoopLogger())
			require.NoError(t, err)
			storedExternalID, err := encSvc.Decrypt(stored.EncryptedSecretData.AWSMarketplace.ExternalID)
			require.NoError(t, err)
			require.Equal(t, issuedExternalID, storedExternalID, "reporting must use the issued external id")

			next, err := svc.SetupConnection(ctx, dto.ConnectionSetupRequest{ProviderType: types.SecretProviderAWSMarketplace})
			require.NoError(t, err)
			require.NotEqual(t, issuedExternalID, next.AWSMarketplace.ExternalID, "a recreated connection must get a new external id")
		})
	}
}

func TestSetupConnection_RejectsProvidersWithoutSetup(t *testing.T) {
	tests := []struct {
		name         string
		providerType types.SecretProvider
	}{
		{name: "a provider with no server-issued values", providerType: types.SecretProviderStripe},
		{name: "a missing provider type", providerType: ""},
		{name: "an unknown provider type", providerType: "not_a_provider"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &config.Configuration{
				Secrets: config.SecretsConfig{EncryptionKey: "test-encryption-key-for-unit-tests-only"},
			}
			svc, _ := newConnectionServiceWithRealFactoryForTest(t, cfg)

			_, err := svc.SetupConnection(testutil.SetupContext(), dto.ConnectionSetupRequest{ProviderType: tt.providerType})
			require.True(t, ierr.IsValidation(err), "got %v", err)
		})
	}
}
