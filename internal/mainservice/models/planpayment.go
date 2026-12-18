package models

import (
	"time"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Estados de un pago del plan (plan_payments.status).
const (
	PlanPaymentPending     = "pending"      // se creó la orden o el pago va en camino (p. ej. OXXO sin pagar)
	PlanPaymentApproved    = "approved"     // aprobado y aplicado a la cuenta (appliedat)
	PlanPaymentRejected    = "rejected"     // rechazado, cancelado o vencido: no se aplica
	PlanPaymentRefunded    = "refunded"     // devuelto después de aplicado
	PlanPaymentChargedBack = "charged_back" // contracargo después de aplicado
	PlanPaymentReview      = "review"       // la orden no cuadra (monto, moneda u otra orden): no se aplica; revisarlo a mano
)

// PlanPayment es un intento de pago del plan con Mercado Pago (colección plan_payments).
// No confundir con Payment (los abonos de los clientes del respaldo, colección payments).
//
// Lo crea POST /payments/checkout en pending, con su orden de Mercado Pago (una orden se
// paga una sola vez); el webhook lo completa con lo que dice el API de Mercado Pago.
// expiresbefore/expiresafter dejan constancia de qué vencimiento tenía la cuenta y cuál le
// quedó al aplicarlo.
type PlanPayment struct {
	ID             primitive.ObjectID `bson:"_id" json:"id"`
	UserID         primitive.ObjectID `bson:"userid" json:"-"`
	Email          string             `bson:"email" json:"-"`
	Plan           string             `bson:"plan" json:"plan"`     // clave del periodo: anual, semestral
	Months         int                `bson:"months" json:"months"` // meses que compra
	Amount         float64            `bson:"amount" json:"amount"` // lo que debe cobrar Mercado Pago
	Currency       string             `bson:"currency" json:"currency"`
	Status         string             `bson:"status" json:"status"`
	MPOrderID      string             `bson:"mp_order_id,omitempty" json:"-"` // id de la orden de Mercado Pago (ORD…); único (índice parcial)
	MPStatus       string             `bson:"mp_status,omitempty" json:"-"`   // el estado tal como lo da Mercado Pago (processed, action_required…)
	MPStatusDetail string             `bson:"mp_status_detail,omitempty" json:"-"`
	Method         string             `bson:"method,omitempty" json:"method,omitempty"` // tipo de medio: credit_card, debit_card, ticket (OXXO)…
	PlanBefore     string             `bson:"planbefore,omitempty" json:"-"`            // typeclient que tenía la cuenta (para revertir un reembolso)
	ExpiresBefore  *time.Time         `bson:"expiresbefore,omitempty" json:"-"`
	ExpiresAfter   *time.Time         `bson:"expiresafter,omitempty" json:"expiresafter,omitempty"`
	AppliedAt      *time.Time         `bson:"appliedat,omitempty" json:"-"`
	RevertedAt     *time.Time         `bson:"revertedat,omitempty" json:"-"`
	CreatedAt      time.Time          `bson:"createdat" json:"createdat"`
	UpdatedAt      time.Time          `bson:"updatedat" json:"-"`
}
