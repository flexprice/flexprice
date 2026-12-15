package service

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/flexprice/flexprice/internal/domain/billingentity"
	"github.com/flexprice/flexprice/internal/domain/pdf"
	"github.com/flexprice/flexprice/internal/domain/settings"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/flexprice/flexprice/internal/utils"
)

// issuerBrand is an issuer's name and branding image keys.
type issuerBrand struct {
	name    string
	logoKey *string
	iconKey *string
}

func (b *issuerBrand) Name() string {
	if b == nil {
		return ""
	}
	return b.name
}

func (b *issuerBrand) LogoKey() *string {
	if b == nil {
		return nil
	}
	return b.logoKey
}

func (b *issuerBrand) IconKey() *string {
	if b == nil {
		return nil
	}
	return b.iconKey
}

// tenantIssuerBranding is the tenant's name with its environment's pair.
func tenantIssuerBranding(ctx context.Context, params ServiceParams, environmentID string) (*issuerBrand, error) {
	t, err := params.TenantRepo.GetByID(ctx, types.GetTenantID(ctx))
	if err != nil {
		return nil, err
	}
	return issuerBranding(ctx, params, t.Name, nil, environmentID)
}

// issuerBranding is the issuer's name with the entity's own pair when it has any asset, else its environment's.
// When the image keys cannot be read it returns the name alone with the error, so a page can still show it.
func issuerBranding(ctx context.Context, params ServiceParams, name string, entity *billingentity.BillingEntity, environmentID string) (*issuerBrand, error) {
	cfg, err := environmentBranding(ctx, params.SettingsRepo, environmentID)
	if err != nil {
		return &issuerBrand{name: name}, err
	}
	logoKey, iconKey := selectBrandingKeys(entity, cfg)
	return &issuerBrand{name: name, logoKey: logoKey, iconKey: iconKey}, nil
}

// brandingPDFImageReadTimeout bounds the image read so a stalled bucket cannot use up the render's deadline.
const brandingPDFImageReadTimeout = 10 * time.Second

// pdfBrandingImages reads the brand's logo, else its icon, for a PDF. A missing image renders without
// branding; any other read failure is returned.
func pdfBrandingImages(ctx context.Context, params ServiceParams, brand *issuerBrand) (logo, icon *pdf.Image, err error) {
	key := brand.LogoKey()
	if key == nil {
		key = brand.IconKey()
	}
	if key == nil {
		return nil, nil, nil
	}

	readCtx, cancel := context.WithTimeout(ctx, brandingPDFImageReadTimeout)
	defer cancel()

	data, err := NewPublicAssetService(params).Read(readCtx, *key)
	if ierr.IsNotFound(err) {
		params.Logger.Info(ctx, "branding image missing, rendering invoice without it", "key", *key)
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	image := &pdf.Image{Data: data, Ext: strings.TrimPrefix(path.Ext(*key), ".")}
	if brand.LogoKey() != nil {
		return image, nil, nil
	}
	return nil, image, nil
}

const (
	brandingMaxUploadBytes = 512 * 1024
	brandingMinSide        = 128
)

// processBrandingImage checks a logo or icon upload and re-encodes it.
func processBrandingImage(data []byte, asset types.BrandingAsset) (*processedImage, error) {
	return processImage(data, brandingMaxUploadBytes, func(width, height int) error {
		return checkBrandingDimensions(asset, width, height)
	})
}

func checkBrandingDimensions(asset types.BrandingAsset, width, height int) error {
	if asset == types.BrandingAssetIcon {
		if width != height {
			return imageRejection("Icon must be square")
		}
		if width < brandingMinSide {
			return imageRejection(fmt.Sprintf("Icon must be at least %d x %d px", brandingMinSide, brandingMinSide))
		}
		return nil
	}
	if width < brandingMinSide || height < brandingMinSide {
		return imageRejection(fmt.Sprintf("Logo must be at least %d px on each side", brandingMinSide))
	}
	return nil
}

// selectBrandingKeys uses the entity's own pair when it has any asset, else the environment's.
func selectBrandingKeys(entity *billingentity.BillingEntity, env *types.BrandingConfig) (logoKey, iconKey *string) {
	if own := entityBranding(entity); own.LogoKey != nil || own.IconKey != nil {
		return own.LogoKey, own.IconKey
	}
	if env == nil {
		return nil, nil
	}
	return env.LogoKey, env.IconKey
}

// entityBranding is the entity's own branding override, empty when it has none.
func entityBranding(entity *billingentity.BillingEntity) types.BrandingConfig {
	if entity == nil || entity.Settings == nil || entity.Settings.BrandingConfig == nil {
		return types.BrandingConfig{}
	}
	return *entity.Settings.BrandingConfig
}

// environmentBranding reads the environment's branding_config from the database; none set means no assets.
func environmentBranding(ctx context.Context, repo settings.Repository, environmentID string) (*types.BrandingConfig, error) {
	stored, err := repo.GetByKeyUncached(ctx, environmentID, types.SettingKeyBrandingConfig)
	if ierr.IsNotFound(err) {
		return &types.BrandingConfig{}, nil
	}
	if err != nil {
		return nil, err
	}
	cfg, err := utils.ToStruct[types.BrandingConfig](stored.Value)
	if err != nil {
		return nil, err
	}
	return &cfg, nil
}
