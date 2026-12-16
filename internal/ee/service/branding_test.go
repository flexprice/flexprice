package service

import (
	"context"
	"testing"

	"github.com/flexprice/flexprice/internal/domain/billingentity"
	"github.com/flexprice/flexprice/internal/domain/pdf"
	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func imageExt(img *pdf.Image) string {
	if img == nil {
		return ""
	}
	return img.Ext
}

func TestPDFBrandingImages(t *testing.T) {
	logoKey, iconKey := lo.ToPtr("t/logo.png"), lo.ToPtr("t/icon.jpg")

	tests := []struct {
		name               string
		brand              *issuerBrand
		stored             map[string][]byte
		readErr            error
		wantLogo, wantIcon string
		wantErr            bool
	}{
		{name: "no images renders unbranded", brand: &issuerBrand{}},
		{name: "logo wins over icon", brand: &issuerBrand{logoKey: logoKey, iconKey: iconKey}, stored: map[string][]byte{"t/logo.png": []byte("logo")}, wantLogo: "png"},
		{name: "icon without a logo", brand: &issuerBrand{iconKey: iconKey}, stored: map[string][]byte{"t/icon.jpg": []byte("icon")}, wantIcon: "jpg"},
		{name: "missing image renders unbranded", brand: &issuerBrand{logoKey: logoKey}},
		{name: "storage failure is returned so the stored PDF is not written unbranded", brand: &issuerBrand{logoKey: logoKey}, readErr: ierr.NewError("timeout").Mark(ierr.ErrHTTPClient), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := newFakeAssetStore()
			for key, data := range tt.stored {
				store.objects[key] = data
			}
			store.readErr = tt.readErr

			logo, icon, err := pdfBrandingImages(context.Background(), assetParams(store), tt.brand)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantLogo, imageExt(logo))
			assert.Equal(t, tt.wantIcon, imageExt(icon))
		})
	}
}

func brandedEntity(logo, icon *string) *billingentity.BillingEntity {
	return &billingentity.BillingEntity{Settings: &types.SettingsOverride{BrandingConfig: &types.BrandingConfig{LogoKey: logo, IconKey: icon}}}
}

func TestSelectBrandingKeys(t *testing.T) {
	envLogo, envIcon := lo.ToPtr("t/e/envlogo.png"), lo.ToPtr("t/e/envicon.png")
	entLogo, entIcon := lo.ToPtr("t/e/entlogo.png"), lo.ToPtr("t/e/enticon.png")
	env := &types.BrandingConfig{LogoKey: envLogo, IconKey: envIcon}

	tests := []struct {
		name               string
		entity             *billingentity.BillingEntity
		env                *types.BrandingConfig
		wantLogo, wantIcon *string
	}{
		{name: "entity icon only never mixes in env logo", entity: brandedEntity(nil, entIcon), env: env, wantIcon: entIcon},
		{name: "entity with both", entity: brandedEntity(entLogo, entIcon), env: env, wantLogo: entLogo, wantIcon: entIcon},
		{name: "entity with none uses env", entity: &billingentity.BillingEntity{}, env: env, wantLogo: envLogo, wantIcon: envIcon},
		{name: "no entity uses env", env: env, wantLogo: envLogo, wantIcon: envIcon},
		{name: "nothing anywhere", env: &types.BrandingConfig{}},
		{name: "no env config", entity: &billingentity.BillingEntity{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logo, icon := selectBrandingKeys(tt.entity, tt.env)
			assert.Equal(t, tt.wantLogo, logo)
			assert.Equal(t, tt.wantIcon, icon)
		})
	}
}
