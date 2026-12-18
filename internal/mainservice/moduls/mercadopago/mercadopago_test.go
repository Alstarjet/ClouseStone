package mercadopago

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVerifySignature(t *testing.T) {
	secret, reqID, dataID, ts := "clave-secreta", "bb56a2f1-6aae-46ac-982e-9dcd3581d08e", "123456", "1742505638683"
	v1 := hex.EncodeToString(Sign(secret, reqID, dataID, ts))
	good := "ts=" + ts + ",v1=" + v1

	// El texto firmado es exactamente el que documenta Mercado Pago.
	if v1 != hex.EncodeToString(hmacOf(secret, "id:123456;request-id:"+reqID+";ts:"+ts+";")) {
		t.Fatal("el manifiesto no es id:…;request-id:…;ts:…;")
	}
	cases := []struct {
		name                       string
		secret, sig, reqID, dataID string
		want                       bool
	}{
		{"válida", secret, good, reqID, dataID, true},
		{"con espacios", secret, "ts=" + ts + ", v1=" + v1, reqID, dataID, true},
		{"otra clave", "otra", good, reqID, dataID, false},
		{"otro pago", secret, good, reqID, "999", false},
		{"otro request-id", secret, good, "otro", dataID, false},
		{"otra marca de tiempo", secret, "ts=1,v1=" + v1, reqID, dataID, false},
		{"sin v1", secret, "ts=" + ts, reqID, dataID, false},
		{"v1 no hexadecimal", secret, "ts=" + ts + ",v1=zz", reqID, dataID, false},
		{"sin header", secret, "", reqID, dataID, false},
		{"sin clave configurada", "", good, reqID, dataID, false},
	}
	for _, c := range cases {
		if got := VerifySignature(c.secret, c.sig, c.reqID, c.dataID); got != c.want {
			t.Errorf("%s: %v; se esperaba %v", c.name, got, c.want)
		}
	}
	// Sin x-request-id esa parte se omite. Un id de orden (ORD…) vale tal cual, como lo usa el
	// SDK oficial, o en minúsculas, como lo pide la documentación general de webhooks.
	asIs := "ts=" + ts + ",v1=" + hex.EncodeToString(hmacOf(secret, "id:ORD01ABC;ts:"+ts+";"))
	lower := "ts=" + ts + ",v1=" + hex.EncodeToString(hmacOf(secret, "id:ord01abc;ts:"+ts+";"))
	if !VerifySignature(secret, asIs, "", "ORD01ABC") || !VerifySignature(secret, lower, "", "ORD01ABC") {
		t.Error("el id de la orden debe validar tal cual y en minúsculas")
	}
	if VerifySignature(secret, asIs, "", "ORD01ABD") {
		t.Error("otra orden no debe validar")
	}
}

func hmacOf(secret, msg string) []byte {
	// Igual que Sign, pero a partir del texto: comprueba el formato del manifiesto.
	return signRaw(secret, msg)
}

func TestClient(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer TEST-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/orders":
			if r.Header.Get("X-Idempotency-Key") != "ref-1" {
				t.Errorf("X-Idempotency-Key = %q", r.Header.Get("X-Idempotency-Key"))
			}
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &got)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"ORD01TEST","status":"created","external_reference":"ref-1","total_amount":"580.00","checkout_url":"https://www.mercadopago.com.mx/checkout/v1/redirect?order_id=ORD01TEST"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/v1/orders/ORD42":
			_, _ = w.Write([]byte(`{"id":"ORD42","status":"processed","status_detail":"accredited","external_reference":"ref-1","total_amount":"580.00","total_paid_amount":"580.00","currency":"MXN","transactions":{"payments":[{"id":"PAY1","status":"processed","payment_method":{"id":"oxxo","type":"ticket"}}]}}`))
		case r.URL.Path == "/v1/orders/ORD404":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message":"falla"}`))
		}
	}))
	defer srv.Close()
	c := New("TEST-token", srv.URL, nil)
	ctx := context.Background()

	req := CheckoutProOrder(580, "ref-1", "Gluzie — plan de pago 1 año", "ana@ejemplo.mx",
		[]Item{{Title: "x", Quantity: 1, UnitPrice: Amount(580), ExternalCode: "gluzie-anual"}},
		&OrderConfig{NotificationURL: "https://back.test/payments/webhook", DefaultPaymentDueDate: "P3D",
			Online: &OnlineConfig{SuccessURL: "https://app.test/ok", AutoReturn: "approved"}})
	res, err := c.CreateOrder(ctx, req, "ref-1")
	if err != nil || res.ID != "ORD01TEST" || !strings.Contains(res.CheckoutURL, "ORD01TEST") {
		t.Fatalf("CreateOrder = %+v, %v", res, err)
	}
	// Lo que pide Checkout Pro vía Orders, con los montos como texto
	want := map[string]any{"type": "online", "processing_mode": "manual", "capture_mode": "automatic_async",
		"total_amount": "580.00", "external_reference": "ref-1"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("orden enviada: %s = %v; se esperaba %v", k, got[k], v)
		}
	}
	if got["payer"].(map[string]any)["email"] != "ana@ejemplo.mx" || got["items"].([]any)[0].(map[string]any)["unit_price"] != "580.00" {
		t.Errorf("orden enviada = %v", got)
	}
	cfg := got["config"].(map[string]any)
	if cfg["notification_url"] != "https://back.test/payments/webhook" || cfg["default_payment_due_date"] != "P3D" ||
		cfg["online"].(map[string]any)["auto_return"] != "approved" {
		t.Errorf("config enviada = %v", cfg)
	}

	o, err := c.GetOrder(ctx, "ORD42")
	if err != nil || o.Status != "processed" || o.StatusDetail != "accredited" || o.TotalPaidAmount != "580.00" || o.Method() != "ticket" {
		t.Fatalf("GetOrder = %+v, %v", o, err)
	}
	if _, err := c.GetOrder(ctx, "ORD404"); !errors.Is(err, ErrNotFound) {
		t.Errorf("404 debe ser ErrNotFound: %v", err)
	}
	if _, err := c.GetOrder(ctx, "ORD500"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("500 debe ser un error pasajero: %v", err)
	}
	if _, err := New("otro", srv.URL, nil).GetOrder(ctx, "ORD42"); err == nil {
		t.Error("con otro token debe fallar")
	}
	if Amount(348) != "348.00" || (Order{}).Method() != "" {
		t.Error("Amount o Method")
	}
}
