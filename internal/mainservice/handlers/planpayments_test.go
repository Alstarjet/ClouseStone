package handlers

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"financial-Assistant/internal/mainservice/ctxkeys"
	"financial-Assistant/internal/mainservice/database"
	"financial-Assistant/internal/mainservice/models"
	"financial-Assistant/internal/mainservice/moduls/mercadopago"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
)

// --- dobles ------------------------------------------------------------------------------

type fakeMP struct {
	order    mercadopago.OrderRequest
	key      string
	orderErr error
	orders   map[string]mercadopago.Order
	getErr   error
}

func (f *fakeMP) CreateOrder(_ context.Context, o mercadopago.OrderRequest, key string) (mercadopago.Order, error) {
	f.order, f.key = o, key
	if f.orderErr != nil {
		return mercadopago.Order{}, f.orderErr
	}
	return mercadopago.Order{ID: "ORD01", Status: "created", CheckoutURL: "https://mp.test/pay?order=ORD01"}, nil
}

func (f *fakeMP) GetOrder(_ context.Context, id string) (mercadopago.Order, error) {
	if f.getErr != nil {
		return mercadopago.Order{}, f.getErr
	}
	o, ok := f.orders[id]
	if !ok {
		return mercadopago.Order{}, mercadopago.ErrNotFound
	}
	return o, nil
}

type fakePayments struct {
	user     models.User
	records  map[primitive.ObjectID]models.PlanPayment
	calls    []string
	applyErr error
}

func newFakePayments() *fakePayments {
	return &fakePayments{
		user:    models.User{ID: primitive.NewObjectID(), Email: "ana@ejemplo.mx", TypeClient: "Quartz"},
		records: map[primitive.ObjectID]models.PlanPayment{},
	}
}

func (f *fakePayments) FindUser(_ context.Context, email string) (models.User, error) {
	if email != f.user.Email {
		return models.User{}, mongo.ErrNoDocuments
	}
	return f.user, nil
}
func (f *fakePayments) CreatePlanPayment(_ context.Context, p *models.PlanPayment) error {
	p.ID = primitive.NewObjectID()
	f.records[p.ID] = *p
	f.calls = append(f.calls, "create")
	return nil
}
func (f *fakePayments) SetPlanPaymentOrder(_ context.Context, id primitive.ObjectID, order string) error {
	r := f.records[id]
	r.MPOrderID = order
	f.records[id] = r
	return nil
}
func (f *fakePayments) FindPlanPayment(_ context.Context, id primitive.ObjectID) (models.PlanPayment, error) {
	r, ok := f.records[id]
	if !ok {
		return models.PlanPayment{}, mongo.ErrNoDocuments
	}
	return r, nil
}
func (f *fakePayments) RecordPlanPaymentStatus(_ context.Context, id primitive.ObjectID, status string, info database.MPInfo) error {
	f.calls = append(f.calls, "record:"+status+":"+info.OrderID)
	return nil
}
func (f *fakePayments) ApplyPlanPayment(_ context.Context, id primitive.ObjectID, info database.MPInfo, now time.Time) (models.PlanPayment, bool, error) {
	if f.applyErr != nil {
		return models.PlanPayment{}, false, f.applyErr
	}
	r := f.records[id]
	f.calls = append(f.calls, "apply:"+info.OrderID)
	if r.AppliedAt != nil {
		return r, false, nil
	}
	r.AppliedAt, r.MPOrderID = &now, info.OrderID
	f.records[id] = r
	return r, true, nil
}
func (f *fakePayments) RevertPlanPayment(_ context.Context, id primitive.ObjectID, status string, info database.MPInfo, _ time.Time) (bool, error) {
	f.calls = append(f.calls, "revert:"+status+":"+info.OrderID)
	return true, nil
}

// --- checkout --------------------------------------------------------------------------------

func checkoutRequestFor(email, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/payments/checkout", strings.NewReader(body))
	if email != "" {
		r = r.WithContext(context.WithValue(r.Context(), ctxkeys.Email, email))
	}
	return r
}

func TestCheckout(t *testing.T) {
	store, mp := newFakePayments(), &fakeMP{}
	cfg := PaymentsConfig{MP: mp, FrontURL: "https://dev.gluzie.com", NotificationURL: "https://back.test/payments/webhook", TicketDays: 3}

	rec := httptest.NewRecorder()
	Checkout(store, cfg).ServeHTTP(rec, checkoutRequestFor("ana@ejemplo.mx", `{"plan":"anual","amount":1}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("estado = %d (%s)", rec.Code, rec.Body)
	}
	var res CheckoutResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.URL != "https://mp.test/pay?order=ORD01" || res.ID == "" {
		t.Fatalf("respuesta = %+v", res)
	}
	id, _ := primitive.ObjectIDFromHex(res.ID)
	saved := store.records[id]
	if saved.Amount != 580 || saved.Months != 12 || saved.Plan != "anual" || saved.Currency != "MXN" ||
		saved.Status != models.PlanPaymentPending || saved.UserID != store.user.ID || saved.MPOrderID != "ORD01" {
		t.Errorf("registro = %+v (el precio lo pone el backend, no el cuerpo)", saved)
	}
	o := mp.order
	if o.ExternalReference != res.ID || mp.key != res.ID || o.TotalAmount != "580.00" || o.Items[0].UnitPrice != "580.00" ||
		o.Type != "online" || o.ProcessingMode != "manual" || o.Payer.Email != "ana@ejemplo.mx" {
		t.Errorf("orden = %+v", o)
	}
	online := o.Config.Online
	if online.SuccessURL != "https://dev.gluzie.com/cuenta?pago=ok&ref="+res.ID || !strings.Contains(online.PendingURL, "pago=pendiente") ||
		online.AutoReturn != "approved" || o.Config.NotificationURL != cfg.NotificationURL || o.Config.DefaultPaymentDueDate != "P3D" {
		t.Errorf("config = %+v / %+v", o.Config, online)
	}

	cases := []struct {
		name  string
		cfg   PaymentsConfig
		email string
		body  string
		code  int
		err   string
	}{
		{"sin configurar", PaymentsConfig{}, "ana@ejemplo.mx", `{"plan":"anual"}`, 503, "payments_not_configured"},
		{"periodo que no existe", cfg, "ana@ejemplo.mx", `{"plan":"mensual"}`, 400, "invalid_plan"},
		{"cuerpo roto", cfg, "ana@ejemplo.mx", `{`, 400, "invalid_body"},
		{"sin correo en el token", cfg, "", `{"plan":"anual"}`, 401, "invalid token claims"},
		{"cuenta que no existe", cfg, "otra@ejemplo.mx", `{"plan":"anual"}`, 401, "user_not_found"},
		{"Mercado Pago falla", PaymentsConfig{MP: &fakeMP{orderErr: errors.New("caído")}}, "ana@ejemplo.mx", `{"plan":"semestral"}`, 502, "payment_provider_error"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		Checkout(store, c.cfg).ServeHTTP(rec, checkoutRequestFor(c.email, c.body))
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.err) {
			t.Errorf("%s: %d %s; se esperaba %d %s", c.name, rec.Code, strings.TrimSpace(rec.Body.String()), c.code, c.err)
		}
	}
}

// --- webhook ---------------------------------------------------------------------------------

const testSecret = "clave-de-prueba"

func webhookRequest(dataID string, signed bool) *http.Request {
	body := `{"action":"order.processed","type":"order","data":{"id":"` + dataID + `"}}`
	r := httptest.NewRequest(http.MethodPost, "/payments/webhook?data.id="+dataID+"&type=order", strings.NewReader(body))
	ts, reqID := "1766080000000", "req-1"
	r.Header.Set("x-request-id", reqID)
	sig := hex.EncodeToString(mercadopago.Sign(testSecret, reqID, dataID, ts))
	if !signed {
		sig = strings.Repeat("0", 64)
	}
	r.Header.Set("x-signature", "ts="+ts+",v1="+sig)
	return r
}

func TestPaymentsWebhook(t *testing.T) {
	store := newFakePayments()
	newRecord := func(orderID string) models.PlanPayment {
		r := models.PlanPayment{ID: primitive.NewObjectID(), UserID: store.user.ID, Plan: "anual", Months: 12, Amount: 580, Currency: "MXN", Status: "pending", MPOrderID: orderID}
		store.records[r.ID] = r
		return r
	}
	order := func(id, status, detail, total string, rec models.PlanPayment) mercadopago.Order {
		return mercadopago.Order{ID: id, Status: status, StatusDetail: detail, ExternalReference: rec.ID.Hex(), TotalAmount: total, TotalPaidAmount: total, Currency: "MXN"}
	}
	paid := newRecord("ORD100")
	cheap := newRecord("ORD101")
	oxxo := newRecord("ORD102")
	failed := newRecord("ORD103")
	mp := &fakeMP{orders: map[string]mercadopago.Order{
		"ORD100": order("ORD100", "processed", "accredited", "580.00", paid),
		"ORD101": order("ORD101", "processed", "accredited", "1.00", cheap),
		"ORD102": order("ORD102", "action_required", "waiting_payment", "580.00", oxxo),
		"ORD103": order("ORD103", "failed", "rejected_by_issuer", "580.00", failed),
		"ORD104": order("ORD104", "processed", "accredited", "580.00", paid), // dice ser de un registro que tiene otra orden
		"ORD200": {ID: "ORD200", Status: "processed", StatusDetail: "accredited", ExternalReference: "pedido-de-otra-tienda", TotalAmount: "580.00"},
	}}
	cfg := PaymentsConfig{MP: mp, WebhookSecret: testSecret}

	send := func(r *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		PaymentsWebhook(store, cfg).ServeHTTP(rec, r)
		return rec
	}
	expect := func(name string, rec *httptest.ResponseRecorder, code int, result string) {
		t.Helper()
		if rec.Code != code || !strings.Contains(rec.Body.String(), result) {
			t.Errorf("%s: %d %s; se esperaba %d %s", name, rec.Code, strings.TrimSpace(rec.Body.String()), code, result)
		}
	}

	expect("firma falsa", send(webhookRequest("ORD100", false)), 401, "invalid signature")
	if len(store.calls) != 0 {
		t.Fatalf("con firma falsa no debe tocar nada: %v", store.calls)
	}
	expect("pagada", send(webhookRequest("ORD100", true)), 200, "applied")
	expect("el mismo aviso otra vez", send(webhookRequest("ORD100", true)), 200, "already_applied")
	expect("monto que no cuadra", send(webhookRequest("ORD101", true)), 200, "review")
	expect("OXXO sin pagar", send(webhookRequest("ORD102", true)), 200, "pending")
	expect("rechazada", send(webhookRequest("ORD103", true)), 200, "rejected")
	expect("otra orden con la referencia de un registro", send(webhookRequest("ORD104", true)), 200, "review")
	expect("orden de otra tienda", send(webhookRequest("ORD200", true)), 200, "not_ours")
	expect("orden que Mercado Pago no tiene", send(webhookRequest("ORD999", true)), 200, "unknown_order")

	want := []string{"apply:ORD100", "apply:ORD100", "record:review:ORD101", "record:pending:ORD102", "record:rejected:ORD103"}
	if strings.Join(store.calls, " ") != strings.Join(want, " ") {
		t.Errorf("llamadas = %v; se esperaban %v", store.calls, want)
	}

	// Reembolso y contracargo
	store.calls = nil
	mp.orders["ORD100"] = order("ORD100", "refunded", "refunded", "580.00", paid)
	expect("reembolso", send(webhookRequest("ORD100", true)), 200, "refunded")
	mp.orders["ORD100"] = order("ORD100", "charged_back", "", "580.00", paid)
	expect("contracargo", send(webhookRequest("ORD100", true)), 200, "charged_back")
	if strings.Join(store.calls, " ") != "revert:refunded:ORD100 revert:charged_back:ORD100" {
		t.Errorf("reembolso: llamadas = %v", store.calls)
	}

	// Otros avisos y fallas
	for _, kind := range []string{"payment", "merchant_order"} {
		other := httptest.NewRequest(http.MethodPost, "/payments/webhook?data.id=1&type="+kind, strings.NewReader(`{}`))
		expect(kind+" se ignora", send(other), 200, "")
	}
	v2 := webhookRequest("ORD102", true)
	v2.URL.RawQuery = "data.id=ORD102&type=orders_v2"
	expect("tipo orders_v2", send(v2), 200, "pending")
	mp.getErr = errors.New("Mercado Pago caído")
	expect("Mercado Pago falla: reintentar", send(webhookRequest("ORD100", true)), 500, "retry")
	mp.getErr = nil
	store.applyErr = database.ErrPlanPaymentConflict
	mp.orders["ORD100"] = order("ORD100", "processed", "accredited", "580.00", paid)
	r := store.records[paid.ID]
	r.AppliedAt = nil
	store.records[paid.ID] = r
	expect("la base falla: reintentar", send(webhookRequest("ORD100", true)), 500, "retry")

	rec := httptest.NewRecorder()
	PaymentsWebhook(store, PaymentsConfig{MP: mp}).ServeHTTP(rec, webhookRequest("ORD100", true))
	expect("sin clave secreta configurada", rec, 503, "payments_not_configured")
}

func TestAmountMatches(t *testing.T) {
	rec := models.PlanPayment{Amount: 348, Currency: "MXN"}
	cases := []struct {
		total, paid, currency string
		want                  bool
	}{
		{"348.00", "348.00", "MXN", true},
		{"348", "", "", true},
		{"348.00", "348.00", "USD", false},
		{"347.99", "347.99", "MXN", false},
		{"348.00", "100.00", "MXN", false},
		{"", "", "MXN", false},
	}
	for _, c := range cases {
		o := mercadopago.Order{TotalAmount: c.total, TotalPaidAmount: c.paid, Currency: c.currency}
		if got := amountMatches(o, rec); got != c.want {
			t.Errorf("amountMatches(%+v) = %v", c, got)
		}
	}
}
