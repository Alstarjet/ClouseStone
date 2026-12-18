package database

import (
	"context"
	"errors"
	"financial-Assistant/internal/mainservice/models"
	"financial-Assistant/internal/mainservice/moduls/plans"
	"fmt"
	"log"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// collPlanPayments guarda los pagos del plan con Mercado Pago. No es `payments`: ésa es
// la de los abonos de los clientes del respaldo.
const collPlanPayments = "plan_payments"

// MPInfo es lo que se anota de una orden consultada en el API de Mercado Pago.
type MPInfo struct {
	OrderID      string
	Status       string // el de Mercado Pago (processed, action_required, failed…)
	StatusDetail string
	Method       string // tipo de medio de pago (credit_card, ticket…)
}

func (info MPInfo) fields() bson.M {
	set := bson.M{
		"mp_order_id":      info.OrderID,
		"mp_status":        info.Status,
		"mp_status_detail": info.StatusDetail,
	}
	if info.Method != "" {
		set["method"] = info.Method
	}
	return set
}

// ErrPlanPaymentConflict: el vencimiento de la cuenta cambió varias veces seguidas mientras
// se aplicaba el pago. No se aplicó; el webhook responde 500 y Mercado Pago lo reintenta.
var ErrPlanPaymentConflict = errors.New("plan_payments: el vencimiento de la cuenta cambió mientras se aplicaba el pago")

// EnsurePlanPaymentIndexes crea los índices de plan_payments (idempotente):
//   - mp_order_id único entre los que lo tienen: una orden de Mercado Pago es de un solo
//     registro.
//   - userid + createdat, para listar los pagos de una cuenta (consola).
func (mc *MongoClient) EnsurePlanPaymentIndexes(ctx context.Context) error {
	coll := mc.client.Database(DataBase).Collection(collPlanPayments)
	_, err := coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
		{
			Keys: bson.D{{Key: "mp_order_id", Value: 1}},
			Options: options.Index().SetUnique(true).SetName("mp_order_id_unique").
				SetPartialFilterExpression(bson.M{"mp_order_id": bson.M{"$type": "string"}}),
		},
		{Keys: bson.D{{Key: "userid", Value: 1}, {Key: "createdat", Value: -1}}, Options: options.Index().SetName("userid_createdat")},
	})
	return err
}

// CreatePlanPayment guarda un pago nuevo (pending) y le pone su _id y sus fechas.
func (mc *MongoClient) CreatePlanPayment(ctx context.Context, p *models.PlanPayment) error {
	p.ID = primitive.NewObjectID()
	now := time.Now().UTC()
	p.CreatedAt, p.UpdatedAt = now, now
	if p.Status == "" {
		p.Status = models.PlanPaymentPending
	}
	_, err := mc.client.Database(DataBase).Collection(collPlanPayments).InsertOne(ctx, p)
	return err
}

// SetPlanPaymentOrder anota la orden de Mercado Pago (el link de pago) del registro.
func (mc *MongoClient) SetPlanPaymentOrder(ctx context.Context, id primitive.ObjectID, orderID string) error {
	_, err := mc.client.Database(DataBase).Collection(collPlanPayments).UpdateOne(ctx,
		bson.M{"_id": id}, bson.M{"$set": bson.M{"mp_order_id": orderID, "updatedat": time.Now().UTC()}})
	return err
}

// FindPlanPayment busca un pago por su _id. mongo.ErrNoDocuments si no existe.
func (mc *MongoClient) FindPlanPayment(ctx context.Context, id primitive.ObjectID) (models.PlanPayment, error) {
	var p models.PlanPayment
	err := mc.client.Database(DataBase).Collection(collPlanPayments).FindOne(ctx, bson.M{"_id": id}).Decode(&p)
	return p, err
}

// RecordPlanPaymentStatus anota un estado que no aplica nada (pending, rejected, review)
// y lo que dijo Mercado Pago. Nunca toca un pago ya aplicado: un aviso viejo que llega
// tarde no lo regresa a pending.
func (mc *MongoClient) RecordPlanPaymentStatus(ctx context.Context, id primitive.ObjectID, status string, info MPInfo) error {
	set := info.fields()
	set["status"] = status
	set["updatedat"] = time.Now().UTC()
	_, err := mc.client.Database(DataBase).Collection(collPlanPayments).UpdateOne(ctx,
		bson.M{"_id": id, "appliedat": bson.M{"$exists": false}}, bson.M{"$set": set})
	return err
}

// ApplyPlanPayment aplica un pago aprobado: le alarga el plan de pago a la cuenta
// (typeclient = Amethyst, planexpiresat según plans.PaidUntil) una sola vez.
//
// Sin transacciones, y a prueba de avisos repetidos, simultáneos o cortados a la mitad:
//  1. Anota en el pago qué vencimiento tiene la cuenta y cuál le va a quedar.
//  2. Cambia la cuenta sólo si su vencimiento sigue siendo el que leyó (si otro pago o la
//     consola lo cambiaron, vuelve a leer y a calcular) y anota en ella este pago
//     (users.lastplanpayment).
//  3. Marca el pago como aplicado (appliedat).
//
// Si se corta entre 2 y 3, el siguiente aviso encuentra la cuenta con este pago y su
// fecha nueva, y sólo hace el paso 3. Regresa el pago y si esta llamada fue la que lo aplicó.
func (mc *MongoClient) ApplyPlanPayment(ctx context.Context, id primitive.ObjectID, info MPInfo, now time.Time) (models.PlanPayment, bool, error) {
	db := mc.client.Database(DataBase)
	pays, users := db.Collection(collPlanPayments), db.Collection("users")

	for attempt := 0; attempt < 5; attempt++ {
		p, err := mc.FindPlanPayment(ctx, id)
		if err != nil {
			return models.PlanPayment{}, false, err
		}
		if p.AppliedAt != nil {
			return p, false, nil
		}
		var user models.User
		if err := users.FindOne(ctx, bson.M{"_id": p.UserID}).Decode(&user); err != nil {
			return p, false, fmt.Errorf("plan_payments: cuenta %s del pago %s: %w", p.UserID.Hex(), p.ID.Hex(), err)
		}

		// ¿Ya se había aplicado y faltó anotarlo (paso 3)?
		if user.LastPlanPaymentID != nil && *user.LastPlanPaymentID == p.ID &&
			p.ExpiresAfter != nil && user.PlanExpiresAt != nil && user.PlanExpiresAt.Equal(*p.ExpiresAfter) {
			p, err = mc.markApplied(ctx, p, now)
			return p, false, err
		}

		// 1. Lo que va a pasar
		before := user.PlanExpiresAt
		after := plans.PaidUntil(user.TypeClient, before, now, p.Months)
		set := info.fields()
		set["status"] = models.PlanPaymentApproved
		set["planbefore"] = user.TypeClient
		set["expiresafter"] = after
		set["updatedat"] = now
		update := bson.M{"$set": set}
		if before != nil {
			set["expiresbefore"] = *before
		} else {
			update["$unset"] = bson.M{"expiresbefore": ""}
		}
		claimed, err := pays.UpdateOne(ctx, bson.M{"_id": p.ID, "appliedat": bson.M{"$exists": false}}, update)
		if err != nil {
			return p, false, err
		}
		if claimed.MatchedCount == 0 {
			continue // otro aviso lo terminó de aplicar: la siguiente vuelta lo ve
		}

		// 2. La cuenta, sólo si su vencimiento sigue igual. bson nil también encuentra el campo ausente.
		var current any
		if before != nil {
			current = *before
		}
		changed, err := users.UpdateOne(ctx,
			bson.M{"_id": user.ID, "planexpiresat": current},
			bson.M{"$set": bson.M{"typeclient": plans.Paid, "planexpiresat": after, "lastplanpayment": p.ID}})
		if err != nil {
			return p, false, err
		}
		if changed.MatchedCount == 0 {
			continue // el vencimiento cambió entre la lectura y la escritura: otra vuelta
		}

		// 3.
		p.ExpiresAfter = &after
		p, err = mc.markApplied(ctx, p, now)
		if err == nil {
			log.Printf("plan_payments: pago %s (orden %s) aplicado a la cuenta %s: vence %s",
				p.ID.Hex(), info.OrderID, user.ID.Hex(), after.Format(time.RFC3339))
		}
		return p, err == nil, err
	}
	return models.PlanPayment{}, false, ErrPlanPaymentConflict
}

func (mc *MongoClient) markApplied(ctx context.Context, p models.PlanPayment, now time.Time) (models.PlanPayment, error) {
	_, err := mc.client.Database(DataBase).Collection(collPlanPayments).UpdateOne(ctx,
		bson.M{"_id": p.ID, "appliedat": bson.M{"$exists": false}},
		bson.M{"$set": bson.M{"appliedat": now, "status": models.PlanPaymentApproved, "updatedat": now}})
	if err != nil {
		return p, err
	}
	p.AppliedAt, p.Status = &now, models.PlanPaymentApproved
	return p, nil
}

// RevertPlanPayment deshace un pago aplicado que Mercado Pago reembolsó o contracargó
// (status refunded o charged_back): la cuenta regresa al plan y al vencimiento que tenía
// antes, sólo si este pago sigue siendo el último que la cambió. Si hubo otro pago o un
// cambio a mano después, no toca la cuenta (se corrige desde la consola) y lo anota en el
// log. Siempre anota el estado en el pago. Regresa si revirtió la cuenta.
func (mc *MongoClient) RevertPlanPayment(ctx context.Context, id primitive.ObjectID, status string, info MPInfo, now time.Time) (bool, error) {
	db := mc.client.Database(DataBase)
	p, err := mc.FindPlanPayment(ctx, id)
	if err != nil {
		return false, err
	}
	set := info.fields()
	set["status"] = status
	set["updatedat"] = now
	if p.AppliedAt == nil || p.RevertedAt != nil || p.ExpiresAfter == nil {
		_, err := db.Collection(collPlanPayments).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": set})
		return false, err
	}

	userSet := bson.M{"typeclient": p.PlanBefore}
	if p.PlanBefore == "" {
		userSet["typeclient"] = plans.Free
	}
	userUpdate := bson.M{"$set": userSet, "$unset": bson.M{"lastplanpayment": ""}}
	if p.ExpiresBefore != nil {
		userSet["planexpiresat"] = *p.ExpiresBefore
	} else {
		userUpdate["$unset"] = bson.M{"lastplanpayment": "", "planexpiresat": ""}
	}
	changed, err := db.Collection("users").UpdateOne(ctx,
		bson.M{"_id": p.UserID, "lastplanpayment": p.ID, "planexpiresat": *p.ExpiresAfter}, userUpdate)
	if err != nil {
		return false, err
	}
	reverted := changed.MatchedCount == 1
	if reverted {
		set["revertedat"] = now
		log.Printf("plan_payments: pago %s (orden %s) %s: la cuenta %s regresó a %q", p.ID.Hex(), info.OrderID, status, p.UserID.Hex(), userSet["typeclient"])
	} else {
		log.Printf("plan_payments: pago %s (orden %s) %s, pero la cuenta %s cambió después: revisarla a mano en la consola", p.ID.Hex(), info.OrderID, status, p.UserID.Hex())
	}
	_, err = db.Collection(collPlanPayments).UpdateOne(ctx, bson.M{"_id": id}, bson.M{"$set": set})
	return reverted, err
}
