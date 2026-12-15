package service

import (
	"context"
	"strings"
	"testing"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeAssetStore keeps objects in memory and counts the calls that reach storage.
type fakeAssetStore struct {
	storage.Storage
	objects map[string][]byte
	readErr error
	calls   int
	uploads int
}

func newFakeAssetStore() *fakeAssetStore {
	return &fakeAssetStore{objects: map[string][]byte{}}
}

func (f *fakeAssetStore) Download(_ context.Context, key string) ([]byte, error) {
	f.calls++
	if f.readErr != nil {
		return nil, f.readErr
	}
	data, ok := f.objects[key]
	if !ok {
		return nil, ierr.NewError("object not found").Mark(ierr.ErrNotFound)
	}
	return data, nil
}

func (f *fakeAssetStore) Exists(_ context.Context, key string) (bool, error) {
	f.calls++
	_, ok := f.objects[key]
	return ok, nil
}

func (f *fakeAssetStore) Upload(_ context.Context, req *storage.UploadRequest) (*storage.UploadResponse, error) {
	f.uploads++
	f.objects[req.Key] = req.Data
	return &storage.UploadResponse{}, nil
}

type fakeAssetResolver struct {
	storage.Resolver
	store    *fakeAssetStore
	noBucket bool
}

func (r *fakeAssetResolver) ForPlatform(context.Context, storage.Purpose) (storage.Storage, error) {
	return r.store, nil
}

func (r *fakeAssetResolver) BucketConfigFor(storage.Purpose) (config.BucketConfig, error) {
	if r.noBucket {
		return config.BucketConfig{}, ierr.NewError("no public_asset bucket configured").Mark(ierr.ErrSystem)
	}
	return config.BucketConfig{Bucket: "assets"}, nil
}

func assetParams(store *fakeAssetStore) ServiceParams {
	return ServiceParams{Logger: logger.NewNoopLogger(), StorageResolver: &fakeAssetResolver{store: store}}
}

func TestPublicAssetGet(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	stored := "tenant_1/" + hash + ".png"
	etag := `"` + hash + `"`

	tests := []struct {
		name            string
		file            string
		ifNoneMatch     string
		readErr         error
		noBucket        bool
		wantNotFound    bool
		wantErr         bool
		wantNotModified bool
		wantStorage     bool
	}{
		{name: "malformed path is not found without a storage call", file: "logo.png", wantNotFound: true},
		{name: "stored image is served", file: hash + ".png", wantStorage: true},
		{name: "matching etag on a stored image is not modified", file: hash + ".png", ifNoneMatch: etag, wantNotModified: true, wantStorage: true},
		{name: "matching etag on a missing image is not found", file: strings.Repeat("cd", 32) + ".png", ifNoneMatch: `"` + strings.Repeat("cd", 32) + `"`, wantNotFound: true, wantStorage: true},
		{name: "missing image is not found", file: strings.Repeat("cd", 32) + ".png", wantNotFound: true, wantStorage: true},
		{name: "no images bucket configured is not found without a storage call", file: hash + ".png", noBucket: true, wantNotFound: true},
		{name: "storage failure is returned, not a 404", file: hash + ".png", readErr: ierr.NewError("timeout").Mark(ierr.ErrHTTPClient), wantErr: true, wantStorage: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeAssetStore()
			store.objects[stored] = []byte("png-bytes")
			store.readErr = tt.readErr

			params := assetParams(store)
			params.StorageResolver.(*fakeAssetResolver).noBucket = tt.noBucket
			asset, err := NewPublicAssetService(params).Get(context.Background(), dto.PublicAssetRequest{
				TenantID: "tenant_1", File: tt.file, IfNoneMatch: tt.ifNoneMatch,
			})

			assert.Equal(t, tt.wantStorage, store.calls > 0)
			switch {
			case tt.wantNotFound:
				assert.True(t, ierr.IsNotFound(err))
			case tt.wantErr:
				require.Error(t, err)
				assert.False(t, ierr.IsNotFound(err))
			case tt.wantNotModified:
				require.NoError(t, err)
				assert.True(t, asset.NotModified)
				assert.Nil(t, asset.Data)
			default:
				require.NoError(t, err)
				assert.Equal(t, []byte("png-bytes"), asset.Data)
				assert.Equal(t, "image/png", asset.ContentType)
				assert.Equal(t, etag, asset.ETag)
			}
		})
	}
}

func TestPublicAssetStoreImageStoresOnce(t *testing.T) {
	store := newFakeAssetStore()
	svc := NewPublicAssetService(assetParams(store))
	ctx := context.WithValue(context.Background(), types.CtxTenantID, "tenant_1")
	img := &processedImage{data: []byte("png-bytes"), ext: "png", hash: strings.Repeat("ab", 32)}

	first, err := svc.StoreImage(ctx, img)
	require.NoError(t, err)
	second, err := svc.StoreImage(ctx, img)
	require.NoError(t, err)

	assert.Equal(t, "tenant_1/"+img.Hash()+".png", first)
	assert.Equal(t, first, second)
	assert.Equal(t, 1, store.uploads)
}

func TestParsePublicAssetPath(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	tests := []struct {
		name, tenant, file string
		ok                 bool
	}{
		{name: "prefixed id", tenant: "tenant_01M77", file: hash + ".png", ok: true},
		{name: "jpg", tenant: "tenant_1", file: hash + ".jpg", ok: true},
		{name: "self-hosted default tenant", tenant: "00000000-0000-0000-0000-000000000000", file: hash + ".png", ok: true},
		{name: "path traversal", tenant: "..", file: hash + ".png"},
		{name: "short hash", tenant: "tenant_1", file: hash[:63] + ".png"},
		{name: "uppercase hash", tenant: "tenant_1", file: strings.ToUpper(hash) + ".png"},
		{name: "gif extension", tenant: "tenant_1", file: hash + ".gif"},
		{name: "id over 50 chars", tenant: strings.Repeat("t", 51), file: hash + ".png"},
		{name: "empty tenant", tenant: "", file: hash + ".png"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, ext, gotHash, ok := parsePublicAssetPath(tt.tenant, tt.file)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.tenant+"/"+tt.file, key)
				assert.Equal(t, tt.file[65:], ext)
				assert.Equal(t, hash, gotHash)
			}
		})
	}
}
