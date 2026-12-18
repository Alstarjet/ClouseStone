package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"financial-Assistant/internal/mainservice/ctxkeys"
	"financial-Assistant/internal/mainservice/database"
	"financial-Assistant/internal/mainservice/models"
	"financial-Assistant/internal/mainservice/moduls/mercadopago"
	"financial-Assistant/internal/mainservice/moduls/plans"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// Pagos del plan con Mercado Pago (Checkout Pro). Diseño: gluzie/diseno-pagos-mercado-pago-2026-11-23.md.
//
//   - POST /payments/checkout (JWT): crea el registro en plan_payments y su orden de
//     Mercado Pago (Checkout Pro vía Orders API), que trae el link de pago.
//   - POST /payments/webhook (firma de Mercado Pago, evento «Order»): consulta la orden en
//     el API y la aplica, la anota o la revierte.

// paymentsStore es lo que usan las rutas de pagos de la base (database.MongoClient).
type paymentsStore interface {
	FindUser(ctx context.Context, email string) (models.User, error)
	CreatePlanPayment(ctx context.Context, p *models.PlanPayment) error
	SetPlanPaymentOrder(ctx context.Context, id primitive.ObjectID, orderID string) error
	FindPlanPayment(ctx context.Context, id primitive.ObjectID) (models.PlanPayment, error)
	RecordPlanPaymentStatus(ctx context.Context, id primitive.ObjectID, status string, info database.MPInfo) error
	ApplyPlanPayment(ctx context.Context, id primitive.ObjectID, info database.MPInfo, now time.Time) (models.PlanPayment, bool, error)
	RevertPlanPayment(ctx context.Context, id primitive.ObjectID, status string, info database.MPInfo, now time.Time) (bool, error)
}

// mpAPI es lo que se usa del API de Mercado Pago (mercadopago.Client).
type mpAPI interface {
	CreateOrder(ctx context.Context, order mercadopago.OrderRequest, idempotencyKey string) (mercadopago.Order, error)
	GetOrder(ctx context.Context, id string) (mercadopago.Order, error)
}

// PaymentsConfig es la configuración de los pagos (variables de Cloud Run).
type PaymentsConfig struct {
	MP              mpAPI  // nil = MP_ACCESS_TOKEN vacío: los pagos no están configurados
	WebhookSecret   string // MP_WEBHOOK_SECRET: clave secreta de webhooks de la aplicación de Mercado Pago
	NotificationURL string // MP_NOTIFICATION_URL: https://<backend>/payments/webhook (vacía = la del panel de Mercado Pago)
	FrontURL        string // URL_FRONT: a dónde regresa la persona (/cuenta?pago=…)
	TicketDays      int    // días para pagar en efectivo (OXXO) antes de que venza
}

// PaymentsConfigFromEnv lee la configuración al arrancar. Sin MP_ACCESS_TOKEN las dos
// rutas responden 503 payments_not_configured y no tocan nada.
func PaymentsConfigFromEnv() PaymentsConfig {
	cfg := PaymentsConfig{
		WebhookSecret:   os.Getenv("MP_WEBHOOK_SECRET"),
		NotificationURL: os.Getenv("MP_NOTIFICATION_URL"),
		FrontURL:        strings.TrimRight(os.Getenv("URL_FRONT"), "/"),
		TicketDays:      3,
	}
	if token := os.Getenv("MP_ACCESS_TOKEN"); token != "" {
		cfg.MP = mercadopago.New(token, "", nil)
	}
	return cfg
}

type checkoutRequest struct {
	Plan string `json:"plan"`
}

// CheckoutResponse: el link de pago de Mercado Pago y el id del registro (para el regreso).
type CheckoutResponse struct {
	URL string `json:"url"`
	ID  string `json:"id"`
}

// Checkout crea un pago pendiente del plan y su link en Mercado Pago. El cliente sólo
// manda el periodo ("anual" o "semestral"); el precio lo pone el backend.
func Checkout(store paymentsStore, cfg PaymentsConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.MP == nil {
			http.Error(w, `{"error":"payments_not_configured"}`, http.StatusServiceUnavailable)
			return
		}
		email, ok := r.Context().Value(ctxkeys.Email).(string)
		if !ok || email == "" {
			http.Error(w, `{"error":"invalid token claims"}`, http.StatusUnauthorized)
			return
		}
		var body checkoutRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&body); err != nil {
			http.Error(w, `{"error":"invalid_body"}`, http.StatusBadRequest)
			return
		}
		period, ok := plans.PeriodFor(body.Plan)
		if !ok {
			http.Error(w, `{"error":"invalid_plan"}`, http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), dbTimeout)
		defer cancel()
		user, err := store.FindUser(ctx, email)
		if err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) {
				http.Error(w, `{"error":"user_not_found"}`, http.StatusUnauthorized)
				return
			}
			log.Printf("Checkout: FindUser: %v", err)
			http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
			return
		}

		payment := models.PlanPayment{
			UserID: user.ID, Email: user.Email, Plan: period.Key, Months: period.Months,
			Amount: period.Price, Currency: "MXN", Status: models.PlanPaymentPending,
		}
		if err := store.CreatePlanPayment(ctx, &payment); err != nil {
			log.Printf("Checkout: CreatePlanPayment: %v", err)
			http.Error(w, `{"error":"internal server error"}`, http.StatusInternalServerError)
			return
		}

		ref := payment.ID.Hex()
		back := func(result string) string { return cfg.FrontURL + "/cuenta?pago=" + result + "&ref=" + ref }
		orderCfg := &mercadopago.OrderConfig{
			NotificationURL:     cfg.NotificationURL,
			StatementDescriptor: "GLUZIE",
			Online:              &mercadopago.OnlineConfig{SuccessURL: back("ok"), PendingURL: back("pendiente"), FailureURL: back("error"), AutoReturn: "approved"},
		}
		if cfg.TicketDays > 0 {
			orderCfg.DefaultPaymentDueDate = fmt.Sprintf("P%dD", cfg.TicketDays)
		}
		order := mercadopago.CheckoutProOrder(period.Price, ref, period.Name, user.Email,
			[]mercadopago.Item{{Title: period.Name, Quantity: 1, UnitPrice: mercadopago.Amount(period.Price), ExternalCode: "gluzie-" + period.Key}},
			orderCfg)
		result, err := cfg.MP.CreateOrder(ctx, order, ref)
		if err != nil {
			log.Printf("Checkout: CreateOrder (pago %s): %v", ref, err)
			http.Error(w, `{"error":"payment_provider_error"}`, http.StatusBadGateway)
			return
		}
		if err := store.SetPlanPaymentOrder(ctx, payment.ID, result.ID); err != nil {
			// El link sirve igual: el webhook encuentra el registro por external_reference.
			log.Printf("Checkout: SetPlanPaymentOrder (pago %s): %v", ref, err)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(CheckoutResponse{URL: result.CheckoutURL, ID: ref})
	})
}

// webhookBody es el aviso de Mercado Pago (sólo lo que se usa).
type webhookBody struct {
	Type string `json:"type"`
	Data struct {
		ID json.RawMessage `json:"id"` // a veces texto, a veces número
	} `json:"data"`
}

// PaymentsWebhook recibe los avisos de Mercado Pago (evento «Order (Mercado Pago)» y
// «Chargebacks», que también llega como order). Revisa la firma, consulta la orden en el
// API y, según su estado, la aplica, la anota o la revierte.
//
// Responde 200 a lo que no hay que reintentar (otro tipo de aviso, una orden que no es de
// Gluzie o que no cuadra) y 500 a una falla pasajera (Mercado Pago o la base), para que
// Mercado Pago lo vuelva a mandar.
func PaymentsWebhook(store paymentsStore, cfg PaymentsConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cfg.MP == nil || cfg.WebhookSecret == "" {
			http.Error(w, `{"error":"payments_not_configured"}`, http.StatusServiceUnavailable)
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
		if err != nil {
			http.Error(w, `{"error":"invalid_body"}`, http.StatusBadRequest)
			return
		}
		var body webhookBody
		_ = json.Unmarshal(raw, &body) // el cuerpo puede venir vacío: manda la URL

		kind := r.URL.Query().Get("type")
		if kind == "" {
			kind = r.URL.Query().Get("topic")
		}
		if kind == "" {
			kind = body.Type
		}
		dataID := r.URL.Query().Get("data.id")
		if dataID == "" {
			dataID = strings.Trim(string(body.Data.ID), `"`)
		}
		// La documentación de Orders lo nombra «order» y en otra página «orders_v2»
		if (kind != "order" && kind != "orders_v2") || dataID == "" {
			w.WriteHeader(http.StatusOK) // payment, merchant_order y otros avisos: no se usan
			return
		}
		if !mercadopago.VerifySignature(cfg.WebhookSecret, r.Header.Get("x-signature"), r.Header.Get("x-request-id"), dataID) {
			log.Printf("PaymentsWebhook: firma no válida (orden %s)", dataID)
			http.Error(w, `{"error":"invalid signature"}`, http.StatusUnauthorized)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), dbTimeout)
		defer cancel()
		status, err := processOrder(ctx, store, cfg.MP, dataID, time.Now().UTC())
		if err != nil {
			log.Printf("PaymentsWebhook: orden %s: %v", dataID, err)
			http.Error(w, `{"error":"retry"}`, http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"result": status})
	})
}

// processOrder consulta la orden en Mercado Pago y hace lo que corresponde. Regresa qué
// hizo (para el log y la respuesta) o un error pasajero que amerita reintento.
//
// Estados de una orden (status / status_detail):
//   - processed / accredited: pagada → se aplica (si el monto y la moneda cuadran).
//   - created, processing, action_required (p. ej. waiting_payment: OXXO sin pagar): pendiente.
//   - failed, canceled, expired: no se pagó.
//   - refunded, charged_back: devuelta o contracargo → se revierte si ya se había aplicado.
func processOrder(ctx context.Context, store paymentsStore, mp mpAPI, orderID string, now time.Time) (string, error) {
	order, err := mp.GetOrder(ctx, orderID)
	if errors.Is(err, mercadopago.ErrNotFound) {
		log.Printf("PaymentsWebhook: Mercado Pago no tiene la orden %s", orderID)
		return "unknown_order", nil
	}
	if err != nil {
		return "", err
	}
	id, err := primitive.ObjectIDFromHex(order.ExternalReference)
	if err != nil {
		log.Printf("PaymentsWebhook: la orden %s no es de Gluzie (external_reference %q)", orderID, order.ExternalReference)
		return "not_ours", nil
	}
	record, err := store.FindPlanPayment(ctx, id)
	if errors.Is(err, mongo.ErrNoDocuments) {
		log.Printf("PaymentsWebhook: la orden %s apunta a %s, que no existe en plan_payments", orderID, id.Hex())
		return "not_ours", nil
	}
	if err != nil {
		return "", err
	}
	// Cada registro tiene su orden (la anota el checkout). Otra orden con la misma referencia
	// no se aplica sobre él: se revisa a mano.
	if record.MPOrderID != "" && record.MPOrderID != order.ID {
		log.Printf("PaymentsWebhook: la orden %s dice ser de %s, que tiene la orden %s: revisarla a mano", order.ID, record.ID.Hex(), record.MPOrderID)
		return "review", nil
	}

	info := database.MPInfo{OrderID: order.ID, Status: order.Status, StatusDetail: order.StatusDetail, Method: order.Method()}

	switch order.Status {
	case "processed":
		if order.StatusDetail != "accredited" {
			// partially_refunded u otro: Gluzie no hace reembolsos parciales
			log.Printf("PaymentsWebhook: orden %s processed/%s sin acción: revisarla a mano", order.ID, order.StatusDetail)
			return "review", nil
		}
		if !amountMatches(order, record) {
			log.Printf("PaymentsWebhook: la orden %s no cuadra con %s (%s pagado de %s %s; se esperaban %.2f %s): no se aplica",
				order.ID, record.ID.Hex(), order.TotalPaidAmount, order.TotalAmount, order.Currency, record.Amount, record.Currency)
			if record.AppliedAt == nil {
				return "review", store.RecordPlanPaymentStatus(ctx, record.ID, models.PlanPaymentReview, info)
			}
			return "review", nil
		}
		_, applied, err := store.ApplyPlanPayment(ctx, record.ID, info, now)
		if err != nil {
			return "", err
		}
		if applied {
			return "applied", nil
		}
		return "already_applied", nil

	case "created", "processing", "action_required":
		return "pending", store.RecordPlanPaymentStatus(ctx, record.ID, models.PlanPaymentPending, info)

	case "failed", "canceled", "expired":
		return "rejected", store.RecordPlanPaymentStatus(ctx, record.ID, models.PlanPaymentRejected, info)

	case "refunded", "charged_back":
		status := models.PlanPaymentRefunded
		if order.Status == "charged_back" {
			status = models.PlanPaymentChargedBack
		}
		if _, err := store.RevertPlanPayment(ctx, record.ID, status, info, now); err != nil {
			return "", err
		}
		return status, nil
	}

	log.Printf("PaymentsWebhook: estado %q de la orden %s sin acción", order.Status, order.ID)
	return "ignored", nil
}

// amountMatches: la orden cobra lo del registro, en pesos, y lo pagado lo cubre.
// La moneda sólo se revisa si Mercado Pago la manda.
func amountMatches(order mercadopago.Order, record models.PlanPayment) bool {
	if order.Currency != "" && order.Currency != record.Currency {
		return false
	}
	total, err := strconv.ParseFloat(order.TotalAmount, 64)
	if err != nil || math.Abs(total-record.Amount) > 0.005 {
		return false
	}
	if order.TotalPaidAmount == "" {
		return true // processed/accredited ya dice que se pagó
	}
	paid, err := strconv.ParseFloat(order.TotalPaidAmount, 64)
	return err == nil && paid+0.005 >= record.Amount
}
