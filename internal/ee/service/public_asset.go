package service

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/config"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/storage"
	"github.com/flexprice/flexprice/internal/types"
)

// PublicAssetService stores images under a tenant by content hash and serves them publicly.
type PublicAssetService interface {
	// StoreImage stores a processed image under the tenant in ctx and returns its asset key.
	StoreImage(ctx context.Context, img *processedImage) (string, error)
	// Get returns a stored asset for the public endpoint; a malformed path is not found without a storage call.
	Get(ctx context.Context, req dto.PublicAssetRequest) (*dto.PublicAsset, error)
	// Read downloads a stored asset by its key.
	Read(ctx context.Context, key string) ([]byte, error)
}

type publicAssetService struct {
	ServiceParams
}

func NewPublicAssetService(params ServiceParams) PublicAssetService {
	return &publicAssetService{ServiceParams: params}
}

func (s *publicAssetService) StoreImage(ctx context.Context, img *processedImage) (string, error) {
	store, err := s.StorageResolver.ForPlatform(ctx, storage.PurposePublicAsset)
	if err != nil {
		return "", err
	}

	key := publicAssetKey(types.GetTenantID(ctx), img)
	exists, err := store.Exists(ctx, key)
	if err != nil {
		s.Logger.Error(ctx, "public asset existence check failed", "error", err, "key", key)
		return "", err
	}
	if exists {
		return key, nil
	}

	format := storage.UploadFormatPNG
	if img.Ext() == "jpg" {
		format = storage.UploadFormatJPEG
	}
	if _, err := store.Upload(ctx, &storage.UploadRequest{Key: key, Data: img.Data(), Format: format}); err != nil {
		s.Logger.Error(ctx, "public asset upload failed", "error", err, "key", key)
		return "", err
	}
	return key, nil
}

func (s *publicAssetService) Get(ctx context.Context, req dto.PublicAssetRequest) (*dto.PublicAsset, error) {
	key, ext, hash, ok := parsePublicAssetPath(req.TenantID, req.File)
	if !ok {
		return nil, ierr.NewError("asset not found").WithHint("Asset not found").Mark(ierr.ErrNotFound)
	}
	// Without an images bucket no asset can exist; a 404 keeps anonymous requests from raising server errors.
	if _, err := s.StorageResolver.BucketConfigFor(storage.PurposePublicAsset); err != nil {
		return nil, ierr.WithError(err).WithHint("Asset not found").Mark(ierr.ErrNotFound)
	}

	asset := &dto.PublicAsset{ContentType: "image/png", ETag: `"` + hash + `"`}
	if ext == "jpg" {
		asset.ContentType = "image/jpeg"
	}
	if req.IfNoneMatch == asset.ETag {
		exists, err := s.exists(ctx, key)
		if err != nil {
			s.Logger.Error(ctx, "public asset existence check failed", "error", err, "tenant_id", req.TenantID, "key", key)
			return nil, err
		}
		if !exists {
			return nil, ierr.NewError("asset not found").WithHint("Asset not found").Mark(ierr.ErrNotFound)
		}
		asset.NotModified = true
		return asset, nil
	}

	var err error
	asset.Data, err = s.Read(ctx, key)
	if err != nil {
		if !ierr.IsNotFound(err) {
			s.Logger.Error(ctx, "public asset read failed", "error", err, "tenant_id", req.TenantID, "key", key)
		}
		return nil, err
	}
	return asset, nil
}

func (s *publicAssetService) Read(ctx context.Context, key string) ([]byte, error) {
	store, err := s.StorageResolver.ForPlatform(ctx, storage.PurposePublicAsset)
	if err != nil {
		return nil, err
	}
	return store.Download(ctx, key)
}

func (s *publicAssetService) exists(ctx context.Context, key string) (bool, error) {
	store, err := s.StorageResolver.ForPlatform(ctx, storage.PurposePublicAsset)
	if err != nil {
		return false, err
	}
	return store.Exists(ctx, key)
}

// publicAssetURL is assets.base_url, a slash and the asset key, or "" when the key or the base URL is unset.
func publicAssetURL(cfg *config.Configuration, key *string) string {
	if key == nil || cfg == nil || cfg.Assets.BaseURL == "" {
		return ""
	}
	return strings.TrimRight(cfg.Assets.BaseURL, "/") + "/" + *key
}

var assetFilePattern = regexp.MustCompile(`^([0-9a-f]{64})\.(png|jpg)$`)
var assetIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,50}$`)

// publicAssetKey is the asset key: <tenant>/<sha256>.<ext>.
func publicAssetKey(tenantID string, img *processedImage) string {
	return fmt.Sprintf("%s/%s.%s", tenantID, img.Hash(), img.Ext())
}

// parsePublicAssetPath validates public asset path segments and returns the asset key.
func parsePublicAssetPath(tenantID, file string) (key, ext, hash string, ok bool) {
	if !assetIDPattern.MatchString(tenantID) {
		return "", "", "", false
	}
	m := assetFilePattern.FindStringSubmatch(file)
	if m == nil {
		return "", "", "", false
	}
	return tenantID + "/" + file, m[2], m[1], true
}
