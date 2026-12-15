package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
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

const (
	assetMaxPixels   = 4_000_000
	assetJPEGQuality = 90
	// assetMaxStoredBytes bounds the re-encoded image, which the asset route holds in memory per request.
	assetMaxStoredBytes = 1 << 20
)

var assetFilePattern = regexp.MustCompile(`^([0-9a-f]{64})\.(png|jpg)$`)
var assetIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,50}$`)

// processedImage is an uploaded image after checks and re-encoding.
type processedImage struct {
	data []byte
	ext  string
	hash string
}

func (i *processedImage) Data() []byte {
	if i == nil {
		return nil
	}
	return i.data
}

func (i *processedImage) Ext() string {
	if i == nil {
		return ""
	}
	return i.ext
}

func (i *processedImage) Hash() string {
	if i == nil {
		return ""
	}
	return i.hash
}

func imageRejection(msg string) error {
	return ierr.NewError(msg).WithHint(msg).Mark(ierr.ErrValidation)
}

// processImage checks an upload against the caller's size and dimension rules and re-encodes it in the same format, dropping metadata.
func processImage(data []byte, maxBytes int, checkDimensions func(width, height int) error) (*processedImage, error) {
	if len(data) > maxBytes {
		return nil, imageRejection(fmt.Sprintf("Image must be %d KB or smaller", maxBytes/1024))
	}

	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || (format != "png" && format != "jpeg") {
		return nil, imageRejection("Only PNG and JPEG images are allowed")
	}
	if cfg.Width*cfg.Height > assetMaxPixels {
		return nil, imageRejection("Image must be 4 megapixels or smaller")
	}

	orientation := 1
	if format == "jpeg" {
		orientation = jpegOrientation(data)
	}
	width, height := cfg.Width, cfg.Height
	if orientation >= 5 {
		width, height = height, width
	}
	if err := checkDimensions(width, height); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	ext := "png"
	if format == "png" {
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, imageRejection("Only PNG and JPEG images are allowed")
		}
		err = png.Encode(&out, img)
		if err != nil {
			return nil, ierr.WithError(err).WithHint("Could not process the image").Mark(ierr.ErrSystem)
		}
	} else {
		ext = "jpg"
		img, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			return nil, imageRejection("Only PNG and JPEG images are allowed")
		}
		err = jpeg.Encode(&out, orientImage(img, orientation), &jpeg.Options{Quality: assetJPEGQuality})
		if err != nil {
			return nil, ierr.WithError(err).WithHint("Could not process the image").Mark(ierr.ErrSystem)
		}
	}
	if out.Len() > assetMaxStoredBytes {
		return nil, imageRejection("Image is too large once processed; save it at a smaller size and try again")
	}

	sum := sha256.Sum256(out.Bytes())
	return &processedImage{data: out.Bytes(), ext: ext, hash: hex.EncodeToString(sum[:])}, nil
}

// jpegOrientation reads the EXIF orientation (1-8) from a JPEG, or 1 when it has none.
func jpegOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	for i := 2; i+4 <= len(data); {
		if data[i] != 0xFF {
			return 1
		}
		marker := data[i+1]
		if marker == 0xDA || marker == 0xD9 {
			return 1
		}
		size := int(binary.BigEndian.Uint16(data[i+2 : i+4]))
		if size < 2 || i+2+size > len(data) {
			return 1
		}
		segment := data[i+4 : i+2+size]
		if marker == 0xE1 && bytes.HasPrefix(segment, []byte("Exif\x00\x00")) {
			return tiffOrientation(segment[6:])
		}
		i += 2 + size
	}
	return 1
}

// tiffOrientation reads tag 0x0112 from the first IFD of an EXIF TIFF block.
func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}

	var order binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		order = binary.LittleEndian
	case "MM":
		order = binary.BigEndian
	default:
		return 1
	}

	ifd := int64(order.Uint32(tiff[4:8]))
	if ifd+2 > int64(len(tiff)) {
		return 1
	}
	entries := int64(order.Uint16(tiff[ifd : ifd+2]))
	for k := int64(0); k < entries; k++ {
		entry := ifd + 2 + 12*k
		if entry+12 > int64(len(tiff)) {
			return 1
		}
		if order.Uint16(tiff[entry:entry+2]) != 0x0112 {
			continue
		}
		value := int(order.Uint16(tiff[entry+8 : entry+10]))
		if value < 1 || value > 8 {
			return 1
		}
		return value
	}
	return 1
}

// orientImage applies an EXIF orientation so the pixels read upright once the tag is dropped.
func orientImage(src image.Image, orientation int) image.Image {
	if orientation < 2 || orientation > 8 {
		return src
	}

	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dw, dh := w, h
	if orientation >= 5 {
		dw, dh = h, w
	}

	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		for x := 0; x < dw; x++ {
			sx, sy := orientedSource(orientation, x, y, w, h)
			dst.Set(x, y, src.At(bounds.Min.X+sx, bounds.Min.Y+sy))
		}
	}
	return dst
}

// orientedSource maps a pixel of the upright image back to the stored image.
func orientedSource(orientation, x, y, w, h int) (int, int) {
	switch orientation {
	case 2:
		return w - 1 - x, y
	case 3:
		return w - 1 - x, h - 1 - y
	case 4:
		return x, h - 1 - y
	case 5:
		return y, x
	case 6:
		return y, h - 1 - x
	case 7:
		return w - 1 - y, h - 1 - x
	default:
		return w - 1 - y, x
	}
}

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
