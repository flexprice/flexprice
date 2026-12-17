package service

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"testing"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func brandingPNG(t testing.TB, w, h int) []byte {
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))))
	return buf.Bytes()
}

func brandingJPEG(t testing.TB, w, h int) []byte {
	var buf bytes.Buffer
	require.NoError(t, jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil))
	return buf.Bytes()
}

// brandingJPEGOriented returns a w x h JPEG carrying an EXIF orientation tag.
func brandingJPEGOriented(t testing.TB, w, h int, orientation uint16) []byte {
	tiff := []byte{'M', 'M', 0, 42, 0, 0, 0, 8, 0, 1, 0x01, 0x12, 0, 3, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(tiff[18:20], orientation)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(segment[2:4], uint16(len(payload)+2))
	segment = append(segment, payload...)
	return append([]byte{0xFF, 0xD8}, append(segment, brandingJPEG(t, w, h)[2:]...)...)
}

// brandingPNGDeclaring returns a tiny PNG whose header claims w x h pixels.
func brandingPNGDeclaring(t testing.TB, w, h uint32) []byte {
	data := brandingPNG(t, 1, 1)
	binary.BigEndian.PutUint32(data[16:20], w)
	binary.BigEndian.PutUint32(data[20:24], h)
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	return data
}

func TestProcessBrandingImage(t *testing.T) {
	exifSegment := append([]byte{0xFF, 0xE1, 0x00, 0x10}, []byte("Exif\x00\x00GPS-LOCATION")...)
	jpegWithExif := append([]byte{0xFF, 0xD8}, append(exifSegment, brandingJPEG(t, 200, 200)[2:]...)...)
	var gif89 bytes.Buffer
	require.NoError(t, gif.Encode(&gif89, image.NewRGBA(image.Rect(0, 0, 200, 200)), nil))

	tests := []struct {
		name    string
		data    []byte
		asset   types.BrandingAsset
		wantErr string
		wantExt string
	}{
		{name: "wide logo at minimum height", data: brandingPNG(t, 600, 128), asset: types.BrandingAssetLogo, wantExt: "png"},
		{name: "square icon", data: brandingPNG(t, 128, 128), asset: types.BrandingAssetIcon, wantExt: "png"},
		{name: "jpeg stays jpeg", data: brandingJPEG(t, 300, 200), asset: types.BrandingAssetLogo, wantExt: "jpg"},
		{name: "non-square icon", data: brandingPNG(t, 200, 100), asset: types.BrandingAssetIcon, wantErr: "Icon must be square"},
		{name: "small icon", data: brandingPNG(t, 100, 100), asset: types.BrandingAssetIcon, wantErr: "Icon must be at least 128 x 128 px"},
		{name: "short logo", data: brandingPNG(t, 600, 100), asset: types.BrandingAssetLogo, wantErr: "Logo must be at least 128 px on each side"},
		{name: "gif", data: gif89.Bytes(), asset: types.BrandingAssetLogo, wantErr: "Only PNG and JPEG images are allowed"},
		{name: "over 512 KB", data: make([]byte, 513*1024), asset: types.BrandingAssetLogo, wantErr: "Image must be 512 KB or smaller"},
		{name: "declares too many pixels", data: brandingPNGDeclaring(t, 20000, 20000), asset: types.BrandingAssetLogo, wantErr: "Image must be 4 megapixels or smaller"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			img, err := processBrandingImage(tt.data, tt.asset)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.True(t, ierr.IsValidation(err))
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantExt, img.Ext())
			assert.Len(t, img.Hash(), 64)
		})
	}

	t.Run("re-encode keeps size and drops metadata", func(t *testing.T) {
		img, err := processBrandingImage(jpegWithExif, types.BrandingAssetIcon)
		require.NoError(t, err)
		assert.NotContains(t, string(img.Data()), "Exif")
		cfg, _, err := image.DecodeConfig(bytes.NewReader(img.Data()))
		require.NoError(t, err)
		assert.Equal(t, 200, cfg.Width)
		assert.Equal(t, 200, cfg.Height)
	})

	t.Run("jpeg is turned upright by its EXIF orientation", func(t *testing.T) {
		img, err := processBrandingImage(brandingJPEGOriented(t, 200, 130, 6), types.BrandingAssetLogo)
		require.NoError(t, err)
		cfg, _, err := image.DecodeConfig(bytes.NewReader(img.Data()))
		require.NoError(t, err)
		assert.Equal(t, 130, cfg.Width)
		assert.Equal(t, 200, cfg.Height)
	})

	t.Run("same input gives same hash", func(t *testing.T) {
		data := brandingPNG(t, 300, 150)
		a, err := processBrandingImage(data, types.BrandingAssetLogo)
		require.NoError(t, err)
		b, err := processBrandingImage(data, types.BrandingAssetLogo)
		require.NoError(t, err)
		assert.Equal(t, a.Hash(), b.Hash())
		key := publicAssetKey("tenant_1", a)
		assert.Equal(t, "tenant_1/"+a.Hash()+".png", key)
	})
}
