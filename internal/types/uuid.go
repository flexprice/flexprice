package types

import (
	"fmt"
	"strings"
	"sync"

	"github.com/oklog/ulid/v2"
	"github.com/teris-io/shortid"
)

// GenerateUUID returns a k-sortable unique identifier
func GenerateUUID() string {
	return ulid.Make().String()
}

// GenerateUUIDWithPrefix returns a k-sortable unique identifier
// with a prefix ex inv_0ujsswThIGTUYm2K8FjOOfXtY1K
func GenerateUUIDWithPrefix(prefix string) string {
	if prefix == "" {
		return GenerateUUID()
	}
	return fmt.Sprintf("%s_%s", prefix, GenerateUUID())
}

// IsPrefixedUUID reports whether id is what GenerateUUIDWithPrefix produces: the prefix, an underscore and a valid ULID.
func IsPrefixedUUID(id, prefix string) bool {
	rest, ok := strings.CutPrefix(id, prefix+"_")
	if !ok {
		return false
	}
	_, err := ulid.ParseStrict(rest)
	return err == nil
}

var (
	sidGenerator *shortid.Shortid
	once         sync.Once
)

// initializeSID initializes the shortid generator once
func initializeSID() {
	var err error
	sidGenerator, err = shortid.New(1, shortid.DefaultABC, 2342)
	if err != nil {
		panic("failed to initialize shortid generator: " + err.Error())
	}
}

// GenerateShortIDWithPrefix returns a short ID with a prefix.
// Total length is capped at 12 characters, e.g., `in_xYZ12A8Q`.
func GenerateShortIDWithPrefix(prefix string) string {
	once.Do(initializeSID)

	id, err := sidGenerator.Generate()
	if err != nil {
		return ""
	}
	id = strings.ReplaceAll(id, "-", "")

	availableLen := 12 - len(prefix)
	if availableLen <= 0 {
		return ""
	}

	if len(id) > availableLen {
		id = id[:availableLen]
	}

	shortId := strings.ToUpper(fmt.Sprintf("%s%s", prefix, id))

	return shortId
}

const (
	// Prefixes for all domains and entities
	UUID_PREFIX_CREDIT_GRANT_APPLICATION         = "cga"
	UUID_PREFIX_CREDIT_NOTE                      = "cn"
	UUID_PREFIX_FEATURE                          = "feat"
	UUID_PREFIX_EVENT                            = "event"
	UUID_PREFIX_EVENT_DELETION_RUN               = "evdrun"
	UUID_PREFIX_METER                            = "meter"
	UUID_PREFIX_METER_USAGE_CHECKPOINT           = "muc"
	UUID_PREFIX_METER_USAGE_CHECKPOINT_WATERMARK = "mucw"
	UUID_PREFIX_METER_USAGE_DAILY_ROLLUP         = "mudr"
	UUID_PREFIX_PLAN                             = "plan"
	UUID_PREFIX_PRICE                            = "price"
	UUID_PREFIX_INVOICE                          = "inv"
	UUID_PREFIX_INVOICE_LINE_ITEM                = "inv_line"
	UUID_PREFIX_SUBSCRIPTION                     = "subs"
	UUID_PREFIX_SUBSCRIPTION_LINE_ITEM           = "subs_line"
	UUID_PREFIX_SUBSCRIPTION_PAUSE               = "pause"
	UUID_PREFIX_SUBSCRIPTION_CHANGE              = "subsc"
	UUID_PREFIX_SUBSCRIPTION_SCHEDULE            = "sched"
	UUID_PREFIX_CUSTOMER                         = "cust"
	UUID_PREFIX_CONTACT_PERSON                   = "cp"
	UUID_PREFIX_CONNECTION                       = "conn"
	UUID_PREFIX_WALLET                           = "wallet"
	UUID_PREFIX_WALLET_TRANSACTION               = "wtxn"
	UUID_PREFIX_WALLET_ALERT                     = "walert"
	UUID_PREFIX_ENVIRONMENT                      = "env"
	UUID_PREFIX_USER                             = "user"
	UUID_PREFIX_TENANT                           = "tenant"
	UUID_PREFIX_ENTITLEMENT                      = "ent"
	UUID_PREFIX_ENTITLEMENT_GRANT                = "eg"
	UUID_PREFIX_PAYMENT                          = "pay"
	UUID_PREFIX_REFUND                           = "refund"
	UUID_PREFIX_BANK_TRANSACTION                 = "btxn"
	UUID_PREFIX_ALIAS                            = "alias"
	UUID_PREFIX_PAYMENT_METHOD                   = "pm"
	UUID_PREFIX_PAYMENT_ATTEMPT                  = "attempt"
	UUID_PREFIX_TASK                             = "task"
	UUID_PREFIX_SECRET                           = "secret"
	UUID_PREFIX_TAX_RATE                         = "taxrate"
	UUID_PREFIX_TAX_ASSOCIATION                  = "ta"
	UUID_PREFIX_TAX_APPLIED                      = "taxapp"
	UUID_PREFIX_CREDIT_GRANT                     = "cg"
	UUID_PREFIX_CHECKOUT_SESSION                 = "cs"
	UUID_PREFIX_COSTSHEET                        = "cost"
	UUID_PREFIX_CREDIT_NOTE_LINE_ITEM            = "cn_line"
	UUID_PREFIX_ENTITY_INTEGRATION_MAPPING       = "eim"
	UUID_PREFIX_USAGE_RECORD                     = "usg_rec"
	UUID_PREFIX_COUPON                           = "coupon"
	UUID_PREFIX_COUPON_ASSOCIATION               = "coupon_assoc"
	UUID_PREFIX_COUPON_APPLICATION               = "coupon_app"
	UUID_PREFIX_PRICE_UNIT                       = "price_unit"
	UUID_PREFIX_ADDON                            = "addon"
	UUID_PREFIX_ADDON_ASSOCIATION                = "addon_assoc"
	UUID_PREFIX_SETTING                          = "setting"
	UUID_PREFIX_ALERT_LOG                        = "alert"
	UUID_PREFIX_ALERT_SETTINGS                   = "alert_set"
	UUID_PREFIX_GROUP                            = "group"
	UUID_PREFIX_WORKFLOW_DEFINITION              = "wfdef"  //nolint:revive // matches the UUID_PREFIX_* convention
	UUID_PREFIX_WORKFLOW_DEFINITION_VERSION      = "wfdefv" //nolint:revive // matches the UUID_PREFIX_* convention
	UUID_PREFIX_WORKFLOW_RUN                     = "wfrun"  //nolint:revive // matches the UUID_PREFIX_* convention
	UUID_PREFIX_SUBSCRIPTION_ENTITLEMENT         = "sub_ent"
	UUID_PREFIX_SUBSCRIPTION_PHASE               = "phase"
	UUID_PREFIX_SYSTEM_EVENT                     = "sys_event"
	UUID_PREFIX_COMMITMENT_BUCKET                = "bucket"
	UUID_PREFIX_INCOMING_WEBHOOK_EVENT           = "fp_webhook"
	UUID_PREFIX_ANALYTICS_VIEW                   = "aview"
	UUID_PREFIX_REVENUE_FACT                     = "revfact"
	UUIDPrefixARRFact                            = "arr"
	UUID_PREFIX_FX_RATE                          = "fxr"
	UUID_PREFIX_HOSTED_INVOICE_TOKEN             = "hit"
	UUID_PREFIX_ACTIVITY                         = "act"
	UUID_PREFIX_PRODUCT                          = "product"
	UUID_PREFIX_CONTRACT                         = "contract"
	UUID_PREFIX_CONTRACT_ASSOCIATION             = "contract_assoc"
	UUID_PREFIX_PERFORMANCE_OBLIGATION           = "pob"
	UUID_PREFIX_ACCOUNTING_PERIOD                = "acct_period"
	UUID_PREFIX_JOURNAL_ENTRY                    = "je"
	UUID_PREFIX_JOURNAL_LINE                     = "jl"
	UUID_PREFIX_EVENT_DELETION_REQUEST           = "evtdel"

	UUID_PREFIX_CUSTOMER_DELETION_REQUEST  = "cdr"
	UUID_PREFIX_CUSTOMER_DELETION_CATEGORY = "cdc"

	// UUID_PREFIX_COMMITMENT prefixes first-class subscription commitment IDs.
	UUID_PREFIX_COMMITMENT = "cmt"

	UUID_PREFIX_BILLING_TERM       = "bterm"
	UUID_PREFIX_BILLING_INSTALMENT = "binst"
	UUID_PREFIX_BILLING_ENTITY     = "be"
	UUID_PREFIX_INVOICE_REMINDER   = "irem"

	// UUID_PREFIX_EMAIL_LOG prefixes customer email log ids, also used as the provider idempotency key.
	UUID_PREFIX_EMAIL_LOG = "email"
	// Dunning thread ids keep this block's UUID_PREFIX_* naming.
	UUID_PREFIX_EMAIL_THREAD = "ethr" //nolint:revive // matches the UUID_PREFIX_* block
	// UUID_PREFIX_SUGGESTION prefixes stored suggestions, such as a reply triage.
	UUID_PREFIX_SUGGESTION = "sugg" //nolint:revive // matches the UUID_PREFIX_* block
	// UUID_PREFIX_PROMISE prefixes a customer's promise to pay an invoice.
	UUID_PREFIX_PROMISE = "prom" //nolint:revive // matches the UUID_PREFIX_* block

	// Temporal workflow prefixes
	UUID_PREFIX_WORKFLOW = "wf"
	UUID_PREFIX_RUN      = "run"
)

const (
	SHORT_ID_PREFIX_CREDIT_NOTE = "CN-"
)

// GenerateWorkflowID generates a unique workflow ID with workflow prefix
func GenerateWorkflowID() string {
	return GenerateUUIDWithPrefix(UUID_PREFIX_WORKFLOW)
}

// GenerateWorkflowIDForType generates a workflow ID with both workflow prefix and type
// Example: "wf_PriceSyncWorkflow_01HQXYZ123ABC"
func GenerateWorkflowIDForType(workflowType string) string {
	if workflowType == "" {
		return GenerateWorkflowID()
	}
	return fmt.Sprintf("%s_%s_%s", UUID_PREFIX_WORKFLOW, workflowType, GenerateUUID())
}

// GenerateTemporalRunID generates a unique run ID for temporal workflows
func GenerateTemporalRunID() string {
	return GenerateUUIDWithPrefix(UUID_PREFIX_RUN)
}

// GenerateWorkflowIDWithContext generates a contextual workflow ID
// Example: "wf_PriceSyncWorkflow_plan123_01HQXYZ123ABC"
func GenerateWorkflowIDWithContext(workflowType, contextID string) string {
	if workflowType == "" {
		return GenerateWorkflowID()
	}
	if contextID == "" {
		return GenerateWorkflowIDForType(workflowType)
	}
	return fmt.Sprintf("%s_%s_%s_%s", UUID_PREFIX_WORKFLOW, workflowType, contextID, GenerateUUID())
}
