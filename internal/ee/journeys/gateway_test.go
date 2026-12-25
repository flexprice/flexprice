package journeys

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"

	"github.com/flexprice/flexprice/internal/api/dto"
	"github.com/flexprice/flexprice/internal/clock"
	"github.com/flexprice/flexprice/internal/ee/service"
	razorpaywebhook "github.com/flexprice/flexprice/internal/integration/razorpay/webhook"
	"github.com/flexprice/flexprice/internal/security"
	"github.com/flexprice/flexprice/internal/types"
	"github.com/samber/lo"
)

// gateway is the payment provider: Razorpay's HTTP API with its own memory of links, cards, payments and refunds.
// The adapter and the webhook handler talking to it are the real ones.
type gateway struct {
	w       *world
	api     *http.ServeMux
	objects map[string]providerObject
	// beforeChargeReply runs once a saved card is charged and before our request gets its reply.
	beforeChargeReply func(payment providerObject)
}

// providerObject is a link, customer, order, payment or refund as the provider's JSON has it.
type providerObject map[string]any

func (o providerObject) id() string { return o["id"].(string) }

// connectGateway connects a Razorpay account whose API is answered by the returned gateway.
func (w *world) connectGateway() *gateway {
	g := &gateway{w: w, api: http.NewServeMux(), objects: map[string]providerObject{}}
	g.api.HandleFunc("POST /v1/customers", g.create("cust", nil))
	g.api.HandleFunc("GET /v1/customers/{id}", g.fetch)
	g.api.HandleFunc("PUT /v1/customers/{id}", g.fetch)
	g.api.HandleFunc("GET /v1/customers/{id}/tokens", g.listCards)
	g.api.HandleFunc("POST /v1/payment_links", g.create("plink", providerObject{"status": "created"}))
	g.api.HandleFunc("GET /v1/payment_links/{id}", g.fetch)
	g.api.HandleFunc("POST /v1/payment_links/{id}/cancel", g.cancelLink)
	g.api.HandleFunc("POST /v1/orders", g.create("order", providerObject{"status": "created"}))
	g.api.HandleFunc("POST /v1/payments/create/recurring", g.chargeCard)
	g.api.HandleFunc("GET /v1/payments/{id}", g.fetch)
	g.api.HandleFunc("POST /v1/payments/{id}/refund", g.refund)
	g.api.HandleFunc("/", func(_ http.ResponseWriter, req *http.Request) {
		w.T().Errorf("the gateway has no answer for %s %s; add it to connectGateway", req.Method, req.URL.Path)
	})

	original := http.DefaultTransport
	http.DefaultTransport = g
	w.T().Cleanup(func() { http.DefaultTransport = original })

	encryption, err := security.NewEncryptionService(w.params.Config, w.params.Logger)
	w.Require().NoError(err)
	_, err = service.NewConnectionService(w.params, encryption).CreateConnection(w.ctx, dto.CreateConnectionRequest{
		Name:         "Razorpay",
		ProviderType: types.SecretProviderRazorpay,
		EncryptedSecretData: types.ConnectionMetadata{Razorpay: &types.RazorpayConnectionMetadata{
			KeyID: "rzp_test_journeys", SecretKey: "secret", WebhookSecret: "secret",
		}},
	})
	w.Require().NoError(err)
	w.params.IntegrationFactory.SetServices(service.NewPaymentService(w.params), service.NewInvoiceService(w.params))
	return g
}

func (g *gateway) RoundTrip(req *http.Request) (*http.Response, error) {
	reply := httptest.NewRecorder()
	g.api.ServeHTTP(reply, req)
	return reply.Result(), nil
}

func (g *gateway) add(prefix string, object providerObject) providerObject {
	object["id"] = fmt.Sprintf("%s_%d", prefix, len(g.objects)+1)
	object["created_at"] = clock.Now().Unix()
	object["short_url"] = "https://rzp.example/" + object.id()
	g.objects[object.id()] = object
	return object
}

func (g *gateway) create(prefix string, initial providerObject) http.HandlerFunc {
	return func(reply http.ResponseWriter, req *http.Request) {
		object := g.body(req)
		maps.Copy(object, initial)
		g.reply(reply, g.add(prefix, object))
	}
}

func (g *gateway) fetch(reply http.ResponseWriter, req *http.Request) {
	g.reply(reply, g.objects[req.PathValue("id")])
}

func (g *gateway) cancelLink(reply http.ResponseWriter, req *http.Request) {
	link := g.objects[req.PathValue("id")]
	if g.linkStatus(link.id()) != "created" {
		g.reject(reply, "the link is closed")
		return
	}
	link["status"] = "cancelled"
	g.reply(reply, link)
}

func (g *gateway) listCards(reply http.ResponseWriter, req *http.Request) {
	cards := []providerObject{}
	for _, object := range g.objects {
		if object["card_owner"] == req.PathValue("id") {
			cards = append(cards, object)
		}
	}
	g.reply(reply, providerObject{"items": cards})
}

func (g *gateway) chargeCard(reply http.ResponseWriter, req *http.Request) {
	payment := g.body(req)
	if payment["contact"] == nil {
		g.reject(reply, "a saved card needs the customer's contact number")
		return
	}
	payment["status"], payment["method"] = "captured", "card"
	g.add("pay", payment)
	if g.beforeChargeReply != nil {
		g.beforeChargeReply(payment)
	}
	g.reply(reply, providerObject{"razorpay_payment_id": payment.id()})
}

func (g *gateway) refund(reply http.ResponseWriter, req *http.Request) {
	payment := g.objects[req.PathValue("id")]
	refunded, _ := payment["amount_refunded"].(float64)
	refunded += g.body(req)["amount"].(float64)
	payment["amount_refunded"] = refunded
	payment["refund_status"] = lo.Ternary(refunded == payment["amount"], "full", "partial")
	g.reply(reply, g.add("rfnd", providerObject{"status": "processed"}))
}

func (g *gateway) body(req *http.Request) providerObject {
	body := providerObject{}
	g.w.Require().NoError(json.NewDecoder(req.Body).Decode(&body))
	return body
}

func (g *gateway) reply(reply http.ResponseWriter, object providerObject) {
	g.w.Require().NoError(json.NewEncoder(reply).Encode(object))
}

func (g *gateway) reject(reply http.ResponseWriter, reason string) {
	reply.WriteHeader(http.StatusBadRequest)
	g.reply(reply, providerObject{"error": providerObject{"description": reason}})
}

// saveCard keeps a card on file for a customer the provider already knows by a payment link.
func (g *gateway) saveCard(customerName string) {
	for id, object := range maps.Clone(g.objects) {
		if object["name"] == customerName {
			g.add("token", providerObject{
				"card_owner": id, "method": "card", "recurring": true, "status": "active",
				"recurring_details": providerObject{"status": "confirmed"},
			})
		}
	}
}

// linkStatus is what the customer finds on opening the link: only a "created" one takes a payment.
func (g *gateway) linkStatus(linkID string) string {
	link := g.objects[linkID]
	expiry, expires := link["expire_by"].(float64)
	if link["status"] == "created" && expires && clock.Now().Unix() >= int64(expiry) {
		return "expired"
	}
	return link["status"].(string)
}

// attempt is the customer paying on the link's page; a declined attempt leaves the link open.
func (g *gateway) attempt(linkID, status string) providerObject {
	link := g.objects[linkID]
	g.w.Require().Equal("created", g.linkStatus(linkID), "the link does not take payments")
	if status == "captured" {
		link["status"] = "paid"
	}
	return g.add("pay", providerObject{
		"amount": link["amount"], "currency": link["currency"], "notes": link["notes"],
		"status": status, "method": "card",
	})
}

// notify delivers the provider's webhook for the payment, "payment.captured" or "payment.failed" by its status.
func (g *gateway) notify(payment providerObject) {
	body, err := json.Marshal(providerObject{
		"event":   fmt.Sprintf("payment.%s", payment["status"]),
		"payload": providerObject{"payment": providerObject{"entity": payment}},
	})
	g.w.Require().NoError(err)
	var event razorpaywebhook.RazorpayWebhookEvent
	g.w.Require().NoError(json.Unmarshal(body, &event))

	params := g.w.params
	razorpay, err := params.IntegrationFactory.GetRazorpayIntegration(g.w.ctx)
	g.w.Require().NoError(err)
	g.w.Require().NoError(razorpay.WebhookHandler.HandleWebhookEvent(g.w.ctx, &event, environmentID, &razorpaywebhook.ServiceDependencies{
		CustomerService:                 service.NewCustomerService(params),
		PaymentService:                  service.NewPaymentService(params),
		InvoiceService:                  service.NewInvoiceService(params),
		PlanService:                     service.NewPlanService(params),
		SubscriptionService:             service.NewSubscriptionService(params),
		EntityIntegrationMappingService: service.NewEntityIntegrationMappingService(params),
		CheckoutSessionService:          service.NewCheckoutSessionService(params),
		RefundService:                   service.NewRefundService(params),
		WebhookPublisher:                params.WebhookPublisher,
		DB:                              params.DB,
	}))
}

// requireHeld checks the money the provider took from customers and did not give back, in cents or paise.
func (g *gateway) requireHeld(want float64, when string) {
	g.w.T().Helper()
	held := 0.0
	for _, object := range g.objects {
		if object["status"] != "captured" {
			continue
		}
		refunded, _ := object["amount_refunded"].(float64)
		held += object["amount"].(float64) - refunded
	}
	g.w.Require().Equal(want, held, "money held by the provider %s", when)
}

// payment reads the payment as we stored it, without asking the provider.
func (w *world) payment(id *string) *dto.PaymentResponse {
	found, err := service.NewPaymentService(w.params).GetPayment(w.ctx, dto.GetPaymentRequest{ID: lo.FromPtr(id), SkipGatewaySync: true})
	w.Require().NoError(err)
	return found
}
