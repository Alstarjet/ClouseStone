// Package mercadopago habla con el API de Mercado Pago para cobrar el plan de pago con
// Checkout Pro vía Orders API: crea la orden (el link de pago) y la consulta por su id.
//
// Nunca se confía en lo que llega al webhook: sólo trae el id de la orden, y el backend la
// consulta aquí con su propio token (GetOrder) antes de aplicar nada.
//
// Se usa Orders y no Preferences + Payments (el evento «Pagos» del panel ya sale como legacy).
// Campos tomados de la referencia (developers/es/reference/online-payments/checkout-pro) y del
// SDK oficial de Go (github.com/mercadopago/sdk-go, pkg/order):
//   - Crear:     POST https://api.mercadopago.com/v1/orders (201 con checkout_url)
//   - Consultar: GET  https://api.mercadopago.com/v1/orders/{id}
package mercadopago

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// BaseURL es la dirección del API. Las credenciales de prueba y las reales usan la misma:
// lo que cambia es el token.
const BaseURL = "https://api.mercadopago.com"

// Client llama al API con el Access Token de la cuenta de vendedor (MP_ACCESS_TOKEN).
type Client struct {
	token string
	base  string
	http  *http.Client
}

// New crea el cliente. base vacía = BaseURL; httpClient nil = uno con 15 s de tiempo límite.
func New(token, base string, httpClient *http.Client) *Client {
	if base == "" {
		base = BaseURL
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &Client{token: token, base: strings.TrimRight(base, "/"), http: httpClient}
}

// Item es lo que se cobra (un solo renglón: el periodo del plan). Los montos van como texto.
type Item struct {
	Title        string `json:"title"`
	Quantity     int    `json:"quantity"`
	UnitPrice    string `json:"unit_price"`
	ExternalCode string `json:"external_code,omitempty"` // máx. 30
}

// Payer: para Checkout Pro el correo es obligatorio.
type Payer struct {
	Email string `json:"email"`
}

// OnlineConfig son las direcciones de regreso de Checkout Pro.
type OnlineConfig struct {
	SuccessURL string `json:"success_url,omitempty"`
	PendingURL string `json:"pending_url,omitempty"`
	FailureURL string `json:"failure_url,omitempty"`
	AutoReturn string `json:"auto_return,omitempty"` // "approved": regresa solo al aprobarse
}

// OrderConfig agrupa regreso y pagos en efectivo. No lleva notification_url: Checkout Pro
// con Orders la rechaza (400 unsupported_properties, probado el 18-dic-2026); los avisos
// llegan a la URL configurada en el panel de la aplicación (Webhooks).
type OrderConfig struct {
	StatementDescriptor   string        `json:"statement_descriptor,omitempty"`
	DefaultPaymentDueDate string        `json:"default_payment_due_date,omitempty"` // ISO 8601 (P3D): plazo de los pagos en efectivo (OXXO)
	Online                *OnlineConfig `json:"online,omitempty"`
}

// OrderRequest es el cuerpo de POST /v1/orders para Checkout Pro (sólo lo que usa Gluzie).
// Para Checkout Pro: type "online", processing_mode "manual", capture_mode "automatic_async".
type OrderRequest struct {
	Type              string       `json:"type"`
	ProcessingMode    string       `json:"processing_mode"`
	CaptureMode       string       `json:"capture_mode"`
	TotalAmount       string       `json:"total_amount"`
	ExternalReference string       `json:"external_reference"` // máx. 64: letras, números, - y _
	Description       string       `json:"description,omitempty"`
	Payer             Payer        `json:"payer"`
	Items             []Item       `json:"items"`
	Config            *OrderConfig `json:"config,omitempty"`
}

// CheckoutProOrder arma la orden de Checkout Pro con los valores fijos que pide Mercado Pago.
func CheckoutProOrder(amount float64, ref, description, email string, items []Item, cfg *OrderConfig) OrderRequest {
	return OrderRequest{
		Type: "online", ProcessingMode: "manual", CaptureMode: "automatic_async",
		TotalAmount: Amount(amount), ExternalReference: ref, Description: description,
		Payer: Payer{Email: email}, Items: items, Config: cfg,
	}
}

// Amount escribe un monto como lo pide Mercado Pago ("580.00").
func Amount(v float64) string {
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// PaymentMethod es el medio con que se pagó (type: credit_card, debit_card, ticket, bank_transfer…).
type PaymentMethod struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// OrderPayment es un pago dentro de la orden.
type OrderPayment struct {
	ID            string        `json:"id"`
	Status        string        `json:"status"`
	StatusDetail  string        `json:"status_detail"`
	Amount        string        `json:"amount"`
	PaidAmount    string        `json:"paid_amount"`
	PaymentMethod PaymentMethod `json:"payment_method"`
}

// Order es una orden consultada o recién creada (sólo los campos que se revisan).
//
// status: created, processing, action_required, processed, failed, canceled, expired,
// refunded, charged_back. status_detail lo precisa (accredited, waiting_payment, in_process…).
type Order struct {
	ID                string `json:"id"`
	Status            string `json:"status"`
	StatusDetail      string `json:"status_detail"`
	ExternalReference string `json:"external_reference"`
	TotalAmount       string `json:"total_amount"`
	TotalPaidAmount   string `json:"total_paid_amount"`
	Currency          string `json:"currency"`
	CheckoutURL       string `json:"checkout_url"` // el link de pago (al crearla)
	Transactions      struct {
		Payments []OrderPayment `json:"payments"`
	} `json:"transactions"`
}

// Method es el tipo de medio de pago del primer pago de la orden ("" si no tiene).
func (o Order) Method() string {
	if len(o.Transactions.Payments) == 0 {
		return ""
	}
	return o.Transactions.Payments[0].PaymentMethod.Type
}

// ErrNotFound: Mercado Pago no tiene esa orden (p. ej. un webhook de otra cuenta o inventado).
var ErrNotFound = errors.New("mercadopago: no existe")

// CreateOrder crea la orden y su link de pago (checkout_url). idempotencyKey evita crear dos
// si se reintenta la misma llamada (se usa el id del registro de plan_payments).
func (c *Client) CreateOrder(ctx context.Context, order OrderRequest, idempotencyKey string) (Order, error) {
	body, err := json.Marshal(order)
	if err != nil {
		return Order{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/orders", bytes.NewReader(body))
	if err != nil {
		return Order{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if idempotencyKey != "" {
		req.Header.Set("X-Idempotency-Key", idempotencyKey)
	}
	var out Order
	if err := c.do(req, &out); err != nil {
		return Order{}, err
	}
	if out.ID == "" || out.CheckoutURL == "" {
		return Order{}, errors.New("mercadopago: la orden llegó sin id o sin checkout_url")
	}
	return out, nil
}

// GetOrder consulta una orden por su id.
func (c *Client) GetOrder(ctx context.Context, id string) (Order, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/v1/orders/"+url.PathEscape(id), nil)
	if err != nil {
		return Order{}, err
	}
	var out Order
	if err := c.do(req, &out); err != nil {
		return Order{}, err
	}
	return out, nil
}

func (c *Client) do(req *http.Request, out any) error {
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("mercadopago: %s %s: %w", req.Method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("mercadopago: leer respuesta: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// El cuerpo de error de Mercado Pago no trae el token; se recorta por si acaso.
		return fmt.Errorf("mercadopago: %s %s respondió %d: %.300s", req.Method, req.URL.Path, resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("mercadopago: respuesta no válida: %w", err)
	}
	return nil
}
