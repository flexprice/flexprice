package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"strings"
	"time"

	ierr "github.com/flexprice/flexprice/internal/errors"
	"github.com/flexprice/flexprice/internal/validator"
)

// ScheduledTaskInterval represents the interval for scheduled tasks
type ScheduledTaskInterval string

const (
	ScheduledTaskIntervalHourly  ScheduledTaskInterval = "hourly"
	ScheduledTaskIntervalDaily   ScheduledTaskInterval = "daily"
	ScheduledTaskIntervalWeekly  ScheduledTaskInterval = "weekly"
	ScheduledTaskIntervalMonthly ScheduledTaskInterval = "monthly"
	ScheduledTaskIntervalManual  ScheduledTaskInterval = "manual"
)

// Validate validates the scheduled task interval
func (s ScheduledTaskInterval) Validate() error {
	allowedIntervals := []ScheduledTaskInterval{
		ScheduledTaskIntervalHourly,
		ScheduledTaskIntervalDaily,
		ScheduledTaskIntervalWeekly,
		ScheduledTaskIntervalMonthly,
		ScheduledTaskIntervalManual,
	}
	if s == "" {
		return ierr.NewError("interval is required").
			WithHint("Scheduled task interval must be specified").
			Mark(ierr.ErrValidation)
	}
	for _, interval := range allowedIntervals {
		if s == interval {
			return nil
		}
	}
	switch s {
	case "15MIN", "30MIN", "custom":
		return ierr.NewError("scheduled task interval is retired").
			WithHintf("Interval %q is retired. Use hourly, daily, weekly, monthly or manual.", string(s)).
			Mark(ierr.ErrValidation)
	}
	return ierr.NewError("invalid scheduled task interval").
		WithHint("Interval must be one of: hourly, daily, weekly, monthly, manual").
		Mark(ierr.ErrValidation)
}

// SupportsEmail reports whether runs may email recipients.
func (s ScheduledTaskInterval) SupportsEmail() bool {
	switch s {
	case ScheduledTaskIntervalDaily, ScheduledTaskIntervalWeekly, ScheduledTaskIntervalMonthly, ScheduledTaskIntervalManual:
		return true
	}
	return false
}

// ExportSchedule is an export's run time.
type ExportSchedule struct {
	Hour   int `json:"hour" minimum:"0" maximum:"23"`
	Minute int `json:"minute" minimum:"0" maximum:"59"`
	// Required for weekly; 0 is Sunday.
	DayOfWeek *int `json:"day_of_week,omitempty" minimum:"0" maximum:"6"`
	// Required for monthly.
	DayOfMonth *int   `json:"day_of_month,omitempty" minimum:"1" maximum:"28"`
	Timezone   string `json:"timezone" binding:"required"`
}

// ScheduledTaskEntityType represents the entity type for scheduled tasks
type ScheduledTaskEntityType string

const (
	ScheduledTaskEntityTypeEvents         ScheduledTaskEntityType = "events"
	ScheduledTaskEntityTypeInvoice        ScheduledTaskEntityType = "invoice"
	ScheduledTaskEntityTypeCreditTopups   ScheduledTaskEntityType = "credit_topups"
	ScheduledTaskEntityTypeWalletDebits   ScheduledTaskEntityType = "wallet_debits"
	ScheduledTaskEntityTypeWalletLedger   ScheduledTaskEntityType = "wallet_ledger"
	ScheduledTaskEntityTypeCreditUsage    ScheduledTaskEntityType = "credit_usage"
	ScheduledTaskEntityTypeUsageAnalytics ScheduledTaskEntityType = "usage_analytics"
	ScheduledTaskEntityTypeRevenueFacts   ScheduledTaskEntityType = "revenue_facts"
	ScheduledTaskEntityTypeReport         ScheduledTaskEntityType = "report"
	ScheduledTaskEntityTypeAnalyticsView  ScheduledTaskEntityType = "analytics_view"
	ScheduledTaskEntityTypeCustomers      ScheduledTaskEntityType = "customers"
)

const (
	MaxExportFilteredCustomers = 10000
	MaxReportFilteredCustomers = 1000
)

// MaxFilteredCustomers is the customer cap for an export source.
func (e ScheduledTaskEntityType) MaxFilteredCustomers() int {
	switch e {
	case ScheduledTaskEntityTypeReport:
		return MaxReportFilteredCustomers
	}
	return MaxExportFilteredCustomers
}

// FilteredCustomersCapError is the over-cap validation error.
func FilteredCustomersCapError(max int) error {
	return ierr.NewErrorf("Filter matches more than %d customers; narrow it", max).
		WithHintf("Filter matches more than %d customers; narrow it", max).
		Mark(ierr.ErrValidation)
}

// ExportOrigin is where an export was created.
type ExportOrigin string

const (
	ExportOriginConsole       ExportOrigin = "console"
	ExportOriginCustomersPage ExportOrigin = "customers_page"
)

// Validate checks the origin; empty is allowed.
func (o ExportOrigin) Validate() error {
	switch o {
	case "", ExportOriginConsole, ExportOriginCustomersPage:
		return nil
	}
	return ierr.NewError("invalid origin").
		WithHint("Origin must be one of: console, customers_page").
		Mark(ierr.ErrValidation)
}

// ValidateExportCustomerFilter rejects id lists a saved export cannot keep.
func ValidateExportCustomerFilter(f *CustomerFilter) error {
	if f != nil && (len(f.CustomerIDs) > 0 || len(f.ExternalIDs) > 0 || f.ExternalID != "") {
		return ierr.NewError("customer ids not supported").
			WithHint("Filter by fields instead of customer ids.").
			Mark(ierr.ErrValidation)
	}
	return nil
}

// One report filter.
type ReportParamFilter struct {
	Field string   `json:"field"`
	Op    string   `json:"op" enums:"eq,in"`
	Value []string `json:"value,omitempty"`
}

// Report export parameters.
type ReportParams struct {
	Shape      string              `json:"shape" validate:"required" enums:"timeseries,breakdown,scalar"`
	Dimensions []string            `json:"dimensions,omitempty"`
	Grain      string              `json:"grain,omitempty" enums:"day,week,month"`
	Currency   string              `json:"currency,omitempty"`
	Filters    []ReportParamFilter `json:"filters,omitempty"`
}

// Report or view source.
type ExportSourceConfig struct {
	ReportKey    string        `json:"report_key,omitempty"`
	ReportParams *ReportParams `json:"report_params,omitempty"`
	ViewID       string        `json:"view_id,omitempty"`
	// Limits the export to matching customers.
	CustomerFilter *CustomerFilter `json:"customer_filter,omitempty"`
}

// UnmarshalJSON rejects unknown customer_filter fields.
func (c *ExportSourceConfig) UnmarshalJSON(data []byte) error {
	type plain ExportSourceConfig
	aux := struct {
		*plain
		CustomerFilter json.RawMessage `json:"customer_filter"`
	}{plain: (*plain)(c)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	c.CustomerFilter = nil
	if len(aux.CustomerFilter) == 0 || string(aux.CustomerFilter) == "null" {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(aux.CustomerFilter))
	dec.DisallowUnknownFields()
	filter := &CustomerFilter{}
	if err := dec.Decode(filter); err != nil {
		if name, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
			return ierr.NewErrorf("unknown customer filter field %s", name).
				WithHintf("Unknown customer filter field: %s", strings.Trim(name, `"`)).
				Mark(ierr.ErrValidation)
		}
		return err
	}
	c.CustomerFilter = filter
	return nil
}

// GetCustomerFilter is nil-safe.
func (c *ExportSourceConfig) GetCustomerFilter() *CustomerFilter {
	if c == nil {
		return nil
	}
	return c.CustomerFilter
}

// Validate validates the entity type
func (e ScheduledTaskEntityType) Validate() error {
	allowedTypes := []ScheduledTaskEntityType{
		ScheduledTaskEntityTypeEvents,
		ScheduledTaskEntityTypeInvoice,
		ScheduledTaskEntityTypeCreditTopups,
		ScheduledTaskEntityTypeWalletDebits,
		ScheduledTaskEntityTypeWalletLedger,
		ScheduledTaskEntityTypeCreditUsage,
		ScheduledTaskEntityTypeUsageAnalytics,
		ScheduledTaskEntityTypeRevenueFacts,
		ScheduledTaskEntityTypeReport,
		ScheduledTaskEntityTypeAnalyticsView,
		ScheduledTaskEntityTypeCustomers,
	}
	if e == "" {
		return ierr.NewError("entity type is required").
			WithHint("Scheduled task entity type must be specified").
			Mark(ierr.ErrValidation)
	}
	for _, entityType := range allowedTypes {
		if e == entityType {
			return nil
		}
	}
	return ierr.NewError("invalid entity type").
		WithHint("Entity type must be one of: events, invoice, credit_topups, wallet_debits, wallet_ledger, credit_usage, usage_analytics, revenue_facts, report, analytics_view, customers").
		Mark(ierr.ErrValidation)
}

// MaxExportEmailRecipients caps recipients per export.
const MaxExportEmailRecipients = 10

// ExportEmailConfig lists export email recipients.
type ExportEmailConfig struct {
	Recipients []string `json:"recipients"`
}

// NormalizeRecipients trims, lowercases and dedupes, keeping order.
func NormalizeRecipients(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		addr := NormalizeEmail(raw)
		if addr == "" {
			continue
		}
		if _, dup := seen[addr]; dup {
			continue
		}
		seen[addr] = struct{}{}
		out = append(out, addr)
	}
	return out
}

// S3CompressionType represents the compression type for S3 uploads
type S3CompressionType string

const (
	S3CompressionTypeNone S3CompressionType = "none"
	S3CompressionTypeGzip S3CompressionType = "gzip"
)

// Validate validates the S3 compression type
func (c S3CompressionType) Validate() error {
	allowedTypes := []S3CompressionType{
		S3CompressionTypeNone,
		S3CompressionTypeGzip,
	}
	if c == "" {
		return nil // Optional field
	}
	for _, compressionType := range allowedTypes {
		if c == compressionType {
			return nil
		}
	}
	return ierr.NewError("invalid S3 compression type").
		WithHint("Compression type must be one of: none, gzip").
		Mark(ierr.ErrValidation)
}

// S3EncryptionType represents the encryption type for S3 uploads
type S3EncryptionType string

const (
	S3EncryptionTypeAES256     S3EncryptionType = "AES256"
	S3EncryptionTypeAwsKms     S3EncryptionType = "aws:kms"
	S3EncryptionTypeAwsKmsDsse S3EncryptionType = "aws:kms:dsse"
)

// Validate validates the S3 encryption type
func (e S3EncryptionType) Validate() error {
	allowedTypes := []S3EncryptionType{
		S3EncryptionTypeAES256,
		S3EncryptionTypeAwsKms,
		S3EncryptionTypeAwsKmsDsse,
	}
	if e == "" {
		return nil // Optional field
	}
	for _, encryptionType := range allowedTypes {
		if e == encryptionType {
			return nil
		}
	}
	return ierr.NewError("invalid S3 encryption type").
		WithHint("Encryption type must be one of: AES256, aws:kms, aws:kms:dsse").
		Mark(ierr.ErrValidation)
}

type StorageExportConfig struct {
	Bucket             string            `json:"bucket"`                         // Storage bucket name
	Region             string            `json:"region"`                         // Cloud region (e.g., "us-west-2"); unused for GCS
	KeyPrefix          string            `json:"key_prefix,omitempty"`           // Optional prefix for object keys (e.g., "flexprice-exports/")
	Compression        S3CompressionType `json:"compression,omitempty"`          // Compression type: "gzip", "none" (default: "none")
	Encryption         S3EncryptionType  `json:"encryption,omitempty"`           // Encryption type: "AES256", "aws:kms", "aws:kms:dsse" (default: "AES256")
	IsFlexpriceManaged bool              `json:"is_flexprice_managed,omitempty"` // If true, use Flexprice-managed storage credentials instead of user-provided
}

// Ent calls this without provider context; skips Region.
func (s *StorageExportConfig) Validate() error {
	if s == nil {
		return nil
	}

	if s.IsFlexpriceManaged {
		return nil
	}

	if s.Bucket == "" {
		return ierr.NewError("bucket is required").
			WithHint("S3 bucket name is required").
			Mark(ierr.ErrValidation)
	}

	if err := s.Compression.Validate(); err != nil {
		return err
	}

	if err := s.Encryption.Validate(); err != nil {
		return err
	}

	return nil
}

// Enforces S3-only Region rule.
func (s *StorageExportConfig) ValidateForProvider(providerType SecretProvider) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if s == nil || s.IsFlexpriceManaged {
		return nil
	}

	if providerType != SecretProviderGCS && s.Region == "" {
		return ierr.NewError("region is required").
			WithHint("AWS region is required").
			Mark(ierr.ErrValidation)
	}

	return nil
}

// S3JobConfig represents the configuration for an S3 export job
// This is stored in the job_config JSON field of scheduled_tasks table
type S3JobConfig struct {
	Bucket               string               `json:"bucket,omitempty"`                 // S3 bucket name
	Region               string               `json:"region,omitempty"`                 // AWS region (e.g., "us-west-2")
	KeyPrefix            string               `json:"key_prefix,omitempty"`             // Optional prefix for S3 keys (e.g., "flexprice-exports/")
	Compression          S3CompressionType    `json:"compression,omitempty"`            // Compression type: "gzip", "none" (default: "none")
	Encryption           S3EncryptionType     `json:"encryption,omitempty"`             // Encryption type: "AES256", "aws:kms", "aws:kms:dsse" (default: "AES256")
	EndpointURL          string               `json:"endpoint_url,omitempty"`           // Custom S3-compatible endpoint URL; must be https on a publicly routable host
	UsePathStyle         bool                 `json:"use_path_style,omitempty"`         // Use path-style addressing (required for MinIO)
	ExportMetadataFields ExportMetadataFields `json:"export_metadata_fields,omitempty"` // Optional user-selected metadata columns
	// Empty means S3 for back-compat.
	Provider SecretProvider `json:"provider,omitempty"`
}

// Ent calls this without provider context; skips Region.
func (s *S3JobConfig) Validate() error {
	if s == nil {
		return ierr.NewError("S3 job config is required").
			WithHint("S3 job configuration must be provided").
			Mark(ierr.ErrValidation)
	}

	if s.Bucket == "" {
		return ierr.NewError("bucket is required").
			WithHint("Storage bucket name is required").
			Mark(ierr.ErrValidation)
	}

	if s.Region == "" && s.Provider != SecretProviderGCS {
		return ierr.NewError("region is required").
			WithHint("AWS region is required").
			Mark(ierr.ErrValidation)
	}

	if err := s.validateEndpointURL(); err != nil {
		return err
	}

	// Validate compression type if provided
	if err := s.Compression.Validate(); err != nil {
		return err
	}

	// Validate encryption type if provided
	if err := s.Encryption.Validate(); err != nil {
		return err
	}

	// Set defaults
	if s.Compression == "" {
		s.Compression = S3CompressionTypeNone
	}
	if s.Encryption == "" {
		s.Encryption = S3EncryptionTypeAES256
	}

	return nil
}

// ValidateForFlexpriceManaged validates only compression and encryption
// Used before populating bucket/region from config
// ValidateForFlexpriceManaged validates only compression and encryption for Flexprice-managed connections
func (s *S3JobConfig) ValidateForFlexpriceManaged() error {
	if s == nil {
		return ierr.NewError("S3 job config is required").
			WithHint("S3 job configuration must be provided").
			Mark(ierr.ErrValidation)
	}

	if err := s.validateEndpointURL(); err != nil {
		return err
	}

	// Only validate compression and encryption (bucket/region will be populated from config)
	if err := s.Compression.Validate(); err != nil {
		return err
	}

	if err := s.Encryption.Validate(); err != nil {
		return err
	}

	return nil
}

// validateEndpointURL rejects a custom S3 endpoint that is not a public https
// host. The endpoint receives SigV4-signed requests carrying our credentials,
// so a tenant-supplied value naming an internal address (the cloud metadata
// service, or any host inside the VPC) must not be accepted. Applied on both
// validation paths because a Flexprice-managed connection can still carry a
// tenant-supplied endpoint.
//
// This intentionally precludes S3-compatible endpoints on private addresses,
// such as a self-hosted MinIO reachable only inside the network. There is no
// way to distinguish a tenant's own MinIO from an internal address chosen to
// make us sign a request against it, because both are simply private hosts
// supplied through the API. Supporting that case needs an operator-controlled
// allowlist in configuration rather than a per-tenant field.
func (s *S3JobConfig) validateEndpointURL() error {
	if s.EndpointURL == "" {
		return nil
	}

	if err := validator.ValidateOutboundURL(s.EndpointURL); err != nil {
		return s.endpointNotPublicError(err)
	}

	// With virtual-hosted addressing the SDK connects to "<bucket>.<endpoint
	// host>", so the bucket name decides the final host. Wildcard DNS such as
	// nip.io turns a bucket like "127-0-0-1" into a loopback target, so the
	// expanded host has to pass the same check as the endpoint itself.
	virtualHostURL, ok, err := virtualHostedEndpointURL(s.EndpointURL, s.Bucket, s.UsePathStyle)
	if err != nil {
		return s.endpointNotPublicError(err)
	}
	if ok {
		if err := validator.ValidateOutboundURL(virtualHostURL); err != nil {
			return s.endpointNotPublicError(err)
		}
	}

	return nil
}

func (s *S3JobConfig) endpointNotPublicError(err error) error {
	return ierr.WithError(err).
		WithHint("S3 endpoint_url must be an https URL pointing to a publicly routable host").
		WithReportableDetails(map[string]any{
			"endpoint_url":   s.EndpointURL,
			"bucket":         s.Bucket,
			"use_path_style": s.UsePathStyle,
		}).
		Mark(ierr.ErrValidation)
}

// virtualHostedEndpointURL returns the URL the S3 SDK connects to when it puts
// the bucket in the host, and false when the SDK uses path-style addressing
// instead. It mirrors the SDK's endpoint rules for https custom endpoints:
// path style is used when forced, when the endpoint host is an IP literal, or
// when the bucket is not a single lowercase DNS label.
func virtualHostedEndpointURL(endpointURL, bucket string, usePathStyle bool) (string, bool, error) {
	if usePathStyle || !isVirtualHostableBucket(bucket) {
		return "", false, nil
	}
	u, err := url.Parse(strings.TrimSpace(endpointURL))
	if err != nil {
		return "", false, errors.New("url must be a valid URL")
	}
	if net.ParseIP(u.Hostname()) != nil {
		return "", false, nil
	}
	u.Host = bucket + "." + u.Host
	return u.String(), true, nil
}

func isVirtualHostableBucket(bucket string) bool {
	if len(bucket) < 3 || len(bucket) > 63 || net.ParseIP(bucket) != nil {
		return false
	}
	for _, r := range bucket {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// SetDefaults sets default values for the S3 job configuration
func (s *S3JobConfig) SetDefaults() {
	if s.Compression == "" {
		s.Compression = S3CompressionTypeNone
	}
	if s.Encryption == "" {
		s.Encryption = S3EncryptionTypeAES256
	}
}

// CreateScheduledTaskInput represents the input for creating a scheduled task
type CreateScheduledTaskInput struct {
	ConnectionID string
	EntityType   ScheduledTaskEntityType
	Interval     ScheduledTaskInterval
	Enabled      bool
	JobConfig    *S3JobConfig
}

// UpdateScheduledTaskInput represents the input for updating a scheduled task
type UpdateScheduledTaskInput struct {
	Interval  *ScheduledTaskInterval
	Enabled   *bool
	JobConfig *S3JobConfig
}

// ExportMetadataEntityType identifies which entity's metadata a field is read from.
type ExportMetadataEntityType string

const (
	ExportMetadataEntityTypeCustomer ExportMetadataEntityType = "customer"
	ExportMetadataEntityTypeWallet   ExportMetadataEntityType = "wallet"
)

// allowedMetadataEntityTypes maps each export entity type to the metadata entity types it supports.
var allowedMetadataEntityTypes = map[ScheduledTaskEntityType][]ExportMetadataEntityType{
	ScheduledTaskEntityTypeCreditUsage:    {ExportMetadataEntityTypeCustomer, ExportMetadataEntityTypeWallet},
	ScheduledTaskEntityTypeUsageAnalytics: {ExportMetadataEntityTypeCustomer},
}

func (e ExportMetadataEntityType) Validate() error {
	allowedTypes := []ExportMetadataEntityType{
		ExportMetadataEntityTypeCustomer,
		ExportMetadataEntityTypeWallet,
	}
	if e == "" {
		return nil // Optional field
	}
	for _, entityType := range allowedTypes {
		if e == entityType {
			return nil
		}
	}
	return ierr.NewError("invalid export metadata field entity_type").
		WithHint("invalid export metadata field entity_type").
		WithReportableDetails(map[string]interface{}{
			"entity_type":   e,
			"allowed_types": allowedTypes,
		}).
		Mark(ierr.ErrValidation)
}

// ExportMetadataField describes one user-selected metadata field to append to an export CSV.
type ExportMetadataField struct {
	EntityType ExportMetadataEntityType `json:"entity_type" validate:"required"` // which entity's metadata to read from
	FieldKey   string                   `json:"field_key" validate:"required"`   // metadata key to look up
	ColumnName string                   `json:"column_name,omitempty"`           // CSV column header to be shown in the exported file
}

// ExportMetadataFields is a named slice type so validation methods can be attached.
type ExportMetadataFields []ExportMetadataField

// ValidateAndDefault validates each field against the allowed metadata entity types for the given
// export entity type, then normalises defaults. The entity-type check runs first so the error
// message is meaningful before any defaulting happens.
func (fields ExportMetadataFields) ValidateAndDefault(exportEntity ScheduledTaskEntityType) error {
	if len(fields) == 0 {
		return nil
	}

	allowed, ok := allowedMetadataEntityTypes[exportEntity]
	if !ok {
		return ierr.NewError("export_metadata_fields are not supported for this export type").
			Mark(ierr.ErrValidation)
	}

	for i := range fields {
		f := &fields[i]
		if f.EntityType == "" {
			return ierr.NewError("export metadata field entity_type is required").
				WithHintf("export_metadata_fields[%d] is missing entity_type", i).
				Mark(ierr.ErrValidation)
		}
		supported := false
		for _, a := range allowed {
			if f.EntityType == a {
				supported = true
				break
			}
		}
		if !supported {
			return ierr.NewError("unsupported metadata entity_type for this export").
				WithHintf("unsupported metadata entity_type for this export").
				WithReportableDetails(map[string]interface{}{
					"index":         i,
					"entity_type":   f.EntityType,
					"allowed_types": allowed,
					"export_entity": exportEntity,
				}).
				Mark(ierr.ErrValidation)
		}
		if f.FieldKey == "" {
			return ierr.NewError("export metadata field field_key is required").
				WithHintf("export_metadata_fields[%d] is missing field_key", i).
				Mark(ierr.ErrValidation)
		}
		if f.ColumnName == "" {
			f.ColumnName = f.FieldKey
		}
	}
	return nil
}

// GetExportMetadataFields returns the export metadata fields slice, safe to call on nil config.
func (s *S3JobConfig) GetExportMetadataFields() ExportMetadataFields {
	if s == nil {
		return nil
	}
	return s.ExportMetadataFields
}

// MaxExportDestinations caps destinations per export.
const MaxExportDestinations = 10

// ExportDestination is one storage target.
type ExportDestination struct {
	ConnectionID string           `json:"connection_id"`
	Bucket       string           `json:"bucket"`
	Region       string           `json:"region,omitempty"`
	KeyPrefix    string           `json:"key_prefix,omitempty"`
	Encryption   S3EncryptionType `json:"encryption,omitempty"`
	EndpointURL  string           `json:"endpoint_url,omitempty"`
	UsePathStyle bool             `json:"use_path_style,omitempty"`
	Provider     SecretProvider   `json:"provider,omitempty"`
}

// JobConfig builds the destination's storage config.
func (d ExportDestination) JobConfig(file *S3JobConfig) *S3JobConfig {
	cfg := &S3JobConfig{
		Bucket:       d.Bucket,
		Region:       d.Region,
		KeyPrefix:    d.KeyPrefix,
		Encryption:   d.Encryption,
		EndpointURL:  d.EndpointURL,
		UsePathStyle: d.UsePathStyle,
		Provider:     d.Provider,
	}
	if file == nil {
		return cfg
	}

	cfg.Compression = file.Compression
	cfg.ExportMetadataFields = file.ExportMetadataFields
	return cfg
}

// DestinationFromJobConfig maps a legacy job config.
func DestinationFromJobConfig(connectionID string, cfg *S3JobConfig, provider SecretProvider) ExportDestination {
	dest := ExportDestination{
		ConnectionID: connectionID,
		Provider:     provider,
	}
	if cfg == nil {
		return dest
	}

	dest.Bucket = cfg.Bucket
	dest.Region = cfg.Region
	dest.KeyPrefix = cfg.KeyPrefix
	dest.Encryption = cfg.Encryption
	dest.EndpointURL = cfg.EndpointURL
	dest.UsePathStyle = cfg.UsePathStyle
	return dest
}

// ValidateDestinations checks count, config and duplicates.
func ValidateDestinations(dests []ExportDestination) error {
	if len(dests) > MaxExportDestinations {
		return ierr.NewErrorf("an export can have at most %d destinations", MaxExportDestinations).
			Mark(ierr.ErrValidation)
	}

	seen := make(map[[3]string]struct{}, len(dests))
	for _, dest := range dests {
		if err := dest.JobConfig(nil).Validate(); err != nil {
			return err
		}

		key := [3]string{strings.TrimSpace(dest.EndpointURL), dest.Bucket, strings.Trim(dest.KeyPrefix, "/")}
		if _, duplicate := seen[key]; duplicate {
			return ierr.NewError("duplicate export destination").
				WithHint("two destinations write to the same bucket and key prefix").
				Mark(ierr.ErrValidation)
		}
		seen[key] = struct{}{}
	}
	return nil
}

// Export delivery types and statuses.
const (
	ExportDeliveryTypeFlexprice = "flexprice"
	ExportDeliveryTypeS3        = "s3"
	ExportDeliveryTypeGCS       = "gcs"
	ExportDeliveryTypeEmail     = "email"

	ExportDeliveryStatusDelivered   = "delivered"
	ExportDeliveryStatusFailed      = "failed"
	ExportDeliveryStatusSkipped     = "skipped"
	ExportDeliveryStatusRateLimited = "rate_limited"
)

// ExportDelivery is one destination result.
type ExportDelivery struct {
	Type         string             `json:"type"`
	Target       string             `json:"target"`
	Status       string             `json:"status"`
	Detail       string             `json:"detail,omitempty"`
	At           time.Time          `json:"at"`
	ConnectionID string             `json:"connection_id,omitempty"`
	ObjectKey    string             `json:"object_key,omitempty"`
	Destination  *ExportDestination `json:"destination,omitempty"`
}

// NewDestinationDelivery returns one destination's result.
func NewDestinationDelivery(d ExportDestination, objectKey, status, detail string, at time.Time) ExportDelivery {
	deliveryType := ExportDeliveryTypeS3
	if d.Provider == SecretProviderGCS {
		deliveryType = ExportDeliveryTypeGCS
	}
	return ExportDelivery{
		Type:         deliveryType,
		Target:       d.Bucket + "/" + d.KeyPrefix,
		Status:       status,
		Detail:       detail,
		At:           at,
		ConnectionID: d.ConnectionID,
		ObjectKey:    objectKey,
		Destination:  &d,
	}
}

// NewFileDelivery returns a delivered entry for the run's file destination.
func NewFileDelivery(connectionID string, cfg *S3JobConfig, at time.Time) ExportDelivery {
	d := ExportDelivery{
		Type:   ExportDeliveryTypeFlexprice,
		Target: "Flexprice",
		Status: ExportDeliveryStatusDelivered,
		At:     at,
	}
	if connectionID == "" {
		return d
	}
	d.Type = ExportDeliveryTypeS3
	d.Target = "s3"
	if cfg != nil {
		d.Target = cfg.Bucket + "/" + cfg.KeyPrefix
		if cfg.Provider == SecretProviderGCS {
			d.Type = ExportDeliveryTypeGCS
		}
	}
	return d
}
