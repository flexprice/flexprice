package ent

import (
	"context"
	"strings"
	"testing"
	"time"

	entgen "github.com/flexprice/flexprice/ent"
	"github.com/flexprice/flexprice/internal/cache"
	domainAddon "github.com/flexprice/flexprice/internal/domain/addon"
	domainAddonAssociation "github.com/flexprice/flexprice/internal/domain/addonassociation"
	domainConnection "github.com/flexprice/flexprice/internal/domain/connection"
	domainCoupon "github.com/flexprice/flexprice/internal/domain/coupon"
	domainCouponApplication "github.com/flexprice/flexprice/internal/domain/coupon_application"
	domainCouponAssociation "github.com/flexprice/flexprice/internal/domain/coupon_association"
	domainCreditGrant "github.com/flexprice/flexprice/internal/domain/creditgrant"
	domainCreditGrantApplication "github.com/flexprice/flexprice/internal/domain/creditgrantapplication"
	domainCreditNote "github.com/flexprice/flexprice/internal/domain/creditnote"
	domainCustomer "github.com/flexprice/flexprice/internal/domain/customer"
	domainEntitlement "github.com/flexprice/flexprice/internal/domain/entitlement"
	domainEntityIntegrationMapping "github.com/flexprice/flexprice/internal/domain/entityintegrationmapping"
	domainEnvironment "github.com/flexprice/flexprice/internal/domain/environment"
	domainFeature "github.com/flexprice/flexprice/internal/domain/feature"
	domainGroup "github.com/flexprice/flexprice/internal/domain/group"
	domainMeter "github.com/flexprice/flexprice/internal/domain/meter"
	domainPaymentMethod "github.com/flexprice/flexprice/internal/domain/paymentmethod"
	domainPlan "github.com/flexprice/flexprice/internal/domain/plan"
	domainPrice "github.com/flexprice/flexprice/internal/domain/price"
	domainPriceUnit "github.com/flexprice/flexprice/internal/domain/priceunit"
	domainSecret "github.com/flexprice/flexprice/internal/domain/secret"
	domainSettings "github.com/flexprice/flexprice/internal/domain/settings"
	domainSub "github.com/flexprice/flexprice/internal/domain/subscription"
	domainTaxRate "github.com/flexprice/flexprice/internal/domain/tax"
	domainTaxApplied "github.com/flexprice/flexprice/internal/domain/taxapplied"
	domainTaxConfig "github.com/flexprice/flexprice/internal/domain/taxassociation"
	domainTenant "github.com/flexprice/flexprice/internal/domain/tenant"
	domainUser "github.com/flexprice/flexprice/internal/domain/user"
	walletdomain "github.com/flexprice/flexprice/internal/domain/wallet"
	"github.com/flexprice/flexprice/internal/logger"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/stretchr/testify/require"
)

type fakeInMemoryCache struct {
	entries map[string]interface{}
}

func newFakeInMemoryCache() *fakeInMemoryCache {
	return &fakeInMemoryCache{entries: map[string]interface{}{}}
}

func (f *fakeInMemoryCache) IsEnabled() bool  { return true }
func (f *fakeInMemoryCache) IsInMemory() bool { return true }

func (f *fakeInMemoryCache) Get(_ context.Context, key string) (interface{}, bool) {
	v, ok := f.entries[key]
	return v, ok
}

func (f *fakeInMemoryCache) Set(_ context.Context, key string, value interface{}, _ time.Duration) {
	f.entries[key] = value
}

func (f *fakeInMemoryCache) Delete(_ context.Context, key string) {
	delete(f.entries, key)
}

func (f *fakeInMemoryCache) DeleteByPrefix(_ context.Context, prefix string) {
	for k := range f.entries {
		if strings.HasPrefix(k, prefix) {
			delete(f.entries, k)
		}
	}
}

func (f *fakeInMemoryCache) Flush(_ context.Context) {
	clear(f.entries)
}

func (f *fakeInMemoryCache) ForceCacheGet(ctx context.Context, key string) (interface{}, bool) {
	return f.Get(ctx, key)
}

func (f *fakeInMemoryCache) ForceCacheSet(ctx context.Context, key string, value interface{}, ttl time.Duration) {
	f.Set(ctx, key, value, ttl)
}

func (f *fakeInMemoryCache) ForceCacheDelete(ctx context.Context, key string) {
	f.Delete(ctx, key)
}

var _ cache.InMemoryCache = (*fakeInMemoryCache)(nil)

type cachedRepoOps struct {
	seed func(context.Context)
	get  func(context.Context) bool
	del  func(context.Context)
}

type cachedRepoCase struct {
	name  string
	build func(client *stubClient, log *logger.Logger) cachedRepoOps
}

func allCachedRepoCases() []cachedRepoCase {
	const id = "entity-1"
	const settingKey = types.SettingKeySubscriptionConfig
	return []cachedRepoCase{
		{
			name: "addon",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &addonRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainAddon.Addon{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "addon_association",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &addonAssociationRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainAddonAssociation.AddonAssociation{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "connection",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &connectionRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainConnection.Connection{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainConnection.Connection{ID: id}) },
				}
			},
		},
		{
			name: "coupon",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &couponRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainCoupon.Coupon{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainCoupon.Coupon{ID: id}) },
				}
			},
		},
		{
			name: "coupon_application",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &couponApplicationRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.SetCache(ctx, &domainCouponApplication.CouponApplication{ID: id})
					},
					get: func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del: func(ctx context.Context) {
						r.DeleteCache(ctx, &domainCouponApplication.CouponApplication{ID: id})
					},
				}
			},
		},
		{
			name: "coupon_association",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &couponAssociationRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.SetCache(ctx, &domainCouponAssociation.CouponAssociation{ID: id})
					},
					get: func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del: func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "credit_grant",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &creditGrantRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainCreditGrant.CreditGrant{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "credit_grant_application",
			build: func(client *stubClient, log *logger.Logger) cachedRepoOps {
				r := &creditGrantApplicationRepository{client: client, log: log, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.SetCache(ctx, &domainCreditGrantApplication.CreditGrantApplication{ID: id})
					},
					get: func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del: func(ctx context.Context) {
						r.DeleteCache(ctx, &domainCreditGrantApplication.CreditGrantApplication{ID: id})
					},
				}
			},
		},
		{
			name: "credit_note",
			build: func(client *stubClient, log *logger.Logger) cachedRepoOps {
				r := &creditnoteRepository{client: client, log: log, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainCreditNote.CreditNote{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "customer",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &customerRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainCustomer.Customer{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainCustomer.Customer{ID: id}) },
				}
			},
		},
		{
			name: "entitlement",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &entitlementRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainEntitlement.Entitlement{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "entitlement_by_entity",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &entitlementRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.setEntityCache(ctx, types.ENTITLEMENT_ENTITY_TYPE_PLAN, id, []*domainEntitlement.Entitlement{{ID: "ent-1"}})
					},
					get: func(ctx context.Context) bool {
						return r.getEntityCache(ctx, types.ENTITLEMENT_ENTITY_TYPE_PLAN, id) != nil
					},
					del: func(ctx context.Context) {
						r.deleteEntityCache(ctx, types.ENTITLEMENT_ENTITY_TYPE_PLAN, id)
					},
				}
			},
		},
		{
			name: "entity_integration_mapping",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &entityIntegrationMappingRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.SetCache(ctx, &domainEntityIntegrationMapping.EntityIntegrationMapping{ID: id})
					},
					get: func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del: func(ctx context.Context) {
						r.DeleteCache(ctx, &domainEntityIntegrationMapping.EntityIntegrationMapping{ID: id})
					},
				}
			},
		},
		{
			name: "environment",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &environmentRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainEnvironment.Environment{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "feature",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &featureRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainFeature.Feature{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "feature_by_meter_id",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &featureRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.setFeatureCacheByMeterID(ctx, &domainFeature.Feature{ID: id, MeterID: "meter-1"})
					},
					get: func(ctx context.Context) bool { return r.getFeatureCacheByMeterID(ctx, "meter-1") != nil },
					del: func(ctx context.Context) { r.deleteFeatureCacheByMeterID(ctx, "meter-1") },
				}
			},
		},
		{
			name: "group",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &groupRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainGroup.Group{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "meter",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &meterRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainMeter.Meter{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "payment_method",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &paymentMethodRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.setCache(ctx, &domainPaymentMethod.PaymentMethod{ID: id}) },
					get:  func(ctx context.Context) bool { return r.getCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.deleteCache(ctx, id) },
				}
			},
		},
		{
			name: "plan",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &planRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainPlan.Plan{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainPlan.Plan{ID: id}) },
				}
			},
		},
		{
			name: "price",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &priceRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainPrice.Price{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "price_unit",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &priceUnitRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainPriceUnit.PriceUnit{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainPriceUnit.PriceUnit{ID: id}) },
				}
			},
		},
		{
			name: "secret",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &secretRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainSecret.Secret{ID: id, Value: "hash-1"}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, "hash-1") != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, "hash-1") },
				}
			},
		},
		{
			name: "settings",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &settingsRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.SetCache(ctx, &domainSettings.Setting{ID: id, Key: settingKey})
					},
					get: func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del: func(ctx context.Context) {
						r.DeleteCache(ctx, &domainSettings.Setting{ID: id, Key: settingKey})
					},
				}
			},
		},
		{
			name: "settings_by_key",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &settingsRepository{client: client, cache: newFakeInMemoryCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) {
						r.SetCacheByKey(ctx, settingKey, "env-1", &domainSettings.Setting{ID: id, Key: settingKey})
					},
					get: func(ctx context.Context) bool {
						s, _ := r.GetCacheByKey(ctx, settingKey, "env-1")
						return s != nil
					},
					del: func(ctx context.Context) { r.DeleteCacheByKey(ctx, settingKey, "env-1") },
				}
			},
		},
		{
			name: "subscription",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &subscriptionRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainSub.Subscription{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "tax_applied",
			build: func(client *stubClient, log *logger.Logger) cachedRepoOps {
				r := &taxappliedRepository{client: client, log: log, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainTaxApplied.TaxApplied{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainTaxApplied.TaxApplied{ID: id}) },
				}
			},
		},
		{
			name: "tax_association",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &taxAssociationRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainTaxConfig.TaxAssociation{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainTaxConfig.TaxAssociation{ID: id}) },
				}
			},
		},
		{
			name: "tax_rate",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &taxrateRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainTaxRate.TaxRate{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, &domainTaxRate.TaxRate{ID: id}) },
				}
			},
		},
		{
			name: "tenant",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &tenantRepository{
					client:        client,
					inMemoryCache: newFakeInMemoryCache(),
					redisCache:    newFakeRedisCache(),
				}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainTenant.Tenant{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "user",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &userRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &domainUser.User{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
		{
			name: "wallet",
			build: func(client *stubClient, _ *logger.Logger) cachedRepoOps {
				r := &walletRepository{client: client, redisCache: newFakeRedisCache()}
				return cachedRepoOps{
					seed: func(ctx context.Context) { r.SetCache(ctx, &walletdomain.Wallet{ID: id}) },
					get:  func(ctx context.Context) bool { return r.GetCache(ctx, id) != nil },
					del:  func(ctx context.Context) { r.DeleteCache(ctx, id) },
				}
			},
		},
	}
}

func TestCachedRepositories_PostCommitDeleteAndTxBypass(t *testing.T) {
	log := logger.NewNoopLogger()

	for _, tc := range allCachedRepoCases() {
		t.Run(tc.name, func(t *testing.T) {
			client := &stubClient{}
			outsideCtx := entitlementCacheTestContext()
			txCtx := types.WithPostCommitHooks(context.WithValue(outsideCtx, txFlagKey{}, true))

			t.Run("no tx deletes immediately", func(t *testing.T) {
				ops := tc.build(client, log)
				ops.seed(outsideCtx)
				require.True(t, ops.get(outsideCtx))

				ops.del(outsideCtx)
				require.False(t, ops.get(outsideCtx))
			})

			t.Run("tx commit defers delete until commit", func(t *testing.T) {
				ops := tc.build(client, log)
				ops.seed(outsideCtx)

				commitCtx := types.WithPostCommitHooks(context.WithValue(outsideCtx, txFlagKey{}, true))
				ops.del(commitCtx)
				require.True(t, ops.get(outsideCtx), "entry must stay cached until commit")

				types.RunPostCommitHooks(commitCtx)
				require.False(t, ops.get(outsideCtx), "entry must be evicted after commit")
			})

			t.Run("tx rollback keeps committed cache entry", func(t *testing.T) {
				ops := tc.build(client, log)
				ops.seed(outsideCtx)

				rollbackCtx := types.WithPostCommitHooks(context.WithValue(outsideCtx, txFlagKey{}, true))
				ops.del(rollbackCtx)
				require.True(t, ops.get(outsideCtx))

				types.DiscardPostCommitHooks(rollbackCtx)
				require.True(t, ops.get(outsideCtx), "rollback must preserve committed entry")
			})

			t.Run("in-tx bypasses shared cache reads and writes", func(t *testing.T) {
				ops := tc.build(client, log)
				ops.seed(txCtx)
				require.False(t, ops.get(outsideCtx), "SetCache inside tx must not populate shared cache")

				ops.seed(outsideCtx)
				require.True(t, ops.get(outsideCtx))
				require.False(t, ops.get(txCtx), "GetCache inside tx must bypass shared cache")
			})
		})
	}
}

func TestSettingsRepository_NotFoundCacheSkipsTransaction(t *testing.T) {
	client := &stubClient{}
	repo := &settingsRepository{client: client, cache: newFakeInMemoryCache()}
	outsideCtx := entitlementCacheTestContext()
	txCtx := context.WithValue(outsideCtx, txFlagKey{}, true)
	const key = types.SettingKeySubscriptionConfig

	repo.SetCacheByKeyNotFound(txCtx, key, "env-1")
	_, notFound := repo.GetCacheByKey(outsideCtx, key, "env-1")
	require.False(t, notFound, "negative cache write inside tx must be skipped")

	repo.SetCacheByKeyNotFound(outsideCtx, key, "env-1")
	_, notFound = repo.GetCacheByKey(outsideCtx, key, "env-1")
	require.True(t, notFound)

	_, notFound = repo.GetCacheByKey(txCtx, key, "env-1")
	require.False(t, notFound, "negative cache read inside tx must be bypassed")
}

func TestConnectionRepository_DeleteAllPublishedCacheAfterCommit(t *testing.T) {
	outsideCtx := entitlementCacheTestContext()
	cacheKey := cache.GenerateKey(outsideCtx, cache.PrefixPublishedConnections)

	tests := []struct {
		name            string
		inTx            bool
		finish          func(context.Context)
		wantCachedAfter bool
	}{
		{name: "no transaction deletes immediately"},
		{name: "commit deletes after commit", inTx: true, finish: types.RunPostCommitHooks},
		{name: "rollback keeps cached list", inTx: true, finish: types.DiscardPostCommitHooks, wantCachedAfter: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redis := newFakeRedisCache()
			repo := &connectionRepository{client: &stubClient{}, redisCache: redis}
			redis.Set(outsideCtx, cacheKey, []*domainConnection.Connection{{ID: "conn-1"}}, cache.ExpiryDefaultRedis)

			callCtx := outsideCtx
			if tt.inTx {
				callCtx = types.WithPostCommitHooks(context.WithValue(outsideCtx, txFlagKey{}, true))
			}

			repo.deleteAllPublishedCache(callCtx)
			_, presentBefore := redis.Get(outsideCtx, cacheKey)
			require.Equal(t, tt.inTx, presentBefore)

			if tt.finish != nil {
				tt.finish(callCtx)
			}
			_, presentAfter := redis.Get(outsideCtx, cacheKey)
			require.Equal(t, tt.wantCachedAfter, presentAfter)
		})
	}
}

func TestDirectCacheReads_BypassInsideTransaction(t *testing.T) {
	log := logger.NewNoopLogger()

	tests := []struct {
		name string
		run  func(ctx context.Context, client *stubClient) error
	}{
		{
			name: "connection ListAllPublished",
			run: func(ctx context.Context, client *stubClient) error {
				redis := newFakeRedisCache()
				cacheKey := cache.GenerateKey(ctx, cache.PrefixPublishedConnections)
				redis.Set(ctx, cacheKey, []*domainConnection.Connection{{ID: "conn-1"}}, cache.ExpiryDefaultRedis)
				repo := &connectionRepository{client: client, log: log, redisCache: redis}
				_, err := repo.ListAllPublished(ctx)
				return err
			},
		},
		{
			name: "meter GetMatchingMetersByEventName",
			run: func(ctx context.Context, client *stubClient) error {
				mem := newFakeInMemoryCache()
				cacheKey := cache.GenerateKey(ctx, cache.PrefixMeter, "event_name", "api_call")
				mem.ForceCacheSet(ctx, cacheKey, []*domainMeter.Meter{{ID: "meter-1"}}, matchingMetersByEventNameCacheTTL)
				repo := &meterRepository{client: client, logger: log, cache: mem}
				_, err := repo.GetMatchingMetersByEventName(ctx, "api_call")
				return err
			},
		},
		{
			name: "price ListByIDs",
			run: func(ctx context.Context, client *stubClient) error {
				redis := newFakeRedisCache()
				cacheKey := cache.GenerateKey(ctx, cache.PrefixPrice, "price-1")
				redis.Set(ctx, cacheKey, &domainPrice.Price{ID: "price-1"}, cache.ExpiryDefaultRedis)
				repo := &priceRepository{client: client, log: log, redisCache: redis}
				_, err := repo.ListByIDs(ctx, []string{"price-1"})
				return err
			},
		},
		{
			name: "tenant GetByID",
			run: func(ctx context.Context, client *stubClient) error {
				mem := newFakeInMemoryCache()
				redis := newFakeRedisCache()
				cacheKey := tenantCacheKey("tenant-1")
				mem.ForceCacheSet(ctx, cacheKey, &domainTenant.Tenant{ID: "tenant-1"}, cache.ExpiryDefaultInMemory)
				redis.Set(ctx, cacheKey, &domainTenant.Tenant{ID: "tenant-1"}, cache.ExpiryDefaultRedis)
				repo := &tenantRepository{client: client, logger: log, inMemoryCache: mem, redisCache: redis}
				_, err := repo.GetByID(ctx, "tenant-1")
				return err
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outsideCtx := entitlementCacheTestContext()

			outsideDrv := &stubDriver{}
			outsideClient := &stubClient{ent: entgen.NewClient(entgen.Driver(outsideDrv))}
			require.NoError(t, tt.run(outsideCtx, outsideClient))
			require.Equal(t, 0, outsideDrv.queries, "outside tx must hit cache")

			inTxDrv := &stubDriver{}
			inTxClient := &stubClient{ent: entgen.NewClient(entgen.Driver(inTxDrv))}
			inTxCtx := context.WithValue(outsideCtx, txFlagKey{}, true)
			require.Error(t, tt.run(inTxCtx, inTxClient))
			require.GreaterOrEqual(t, inTxDrv.queries, 1, "inside tx must bypass cache and query DB")
		})
	}
}
