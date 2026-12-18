package handlers

import (
	"context"
	"financial-Assistant/internal/mainservice/database"
	"financial-Assistant/internal/mainservice/database/mongotest"
	"financial-Assistant/internal/mainservice/models"
	"financial-Assistant/internal/mainservice/moduls/plans"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

// Pagos del plan con MongoDB (se salta sin CLOUSESTONE_TEST_MONGO_URI).

type planState struct {
	TypeClient    string              `bson:"typeclient"`
	PlanExpiresAt *time.Time          `bson:"planexpiresat"`
	LastPayment   *primitive.ObjectID `bson:"lastplanpayment"`
}

func readPlan(t *testing.T, db *database.MongoClient, email string) planState {
	t.Helper()
	var s planState
	if err := mongotest.Raw(t, db).Collection("users").FindOne(context.Background(), bson.M{"email": email}).Decode(&s); err != nil {
		t.Fatalf("readPlan(%q): %v", email, err)
	}
	return s
}

func newPlanPayment(t *testing.T, db *database.MongoClient, user models.User, plan string) models.PlanPayment {
	t.Helper()
	period, _ := plans.PeriodFor(plan)
	p := models.PlanPayment{UserID: user.ID, Email: user.Email, Plan: plan, Months: period.Months, Amount: period.Price, Currency: "MXN"}
	if err := db.CreatePlanPayment(context.Background(), &p); err != nil {
		t.Fatalf("CreatePlanPayment: %v", err)
	}
	return p
}

func TestApplyPlanPaymentWithMongo(t *testing.T) {
	db := mongotest.Connect(t)
	ctx := context.Background()
	if err := db.EnsurePlanPaymentIndexes(ctx); err != nil {
		t.Fatalf("EnsurePlanPaymentIndexes: %v", err)
	}
	now := time.Date(2026, 12, 18, 18, 0, 0, 0, time.UTC)
	user := registerUser(t, db, "paga@ejemplo.mx")

	// 1. Gratis → paga un año: desde hoy.
	first := newPlanPayment(t, db, user, "anual")
	info := database.MPInfo{OrderID: "ORD1001", Status: "processed", Method: "credit_card"}
	p, applied, err := db.ApplyPlanPayment(ctx, first.ID, info, now)
	if err != nil || !applied {
		t.Fatalf("primer pago: applied=%v err=%v", applied, err)
	}
	year := plans.PaidUntil(plans.Free, nil, now, 12)
	s := readPlan(t, db, "paga@ejemplo.mx")
	if s.TypeClient != plans.Paid || s.PlanExpiresAt == nil || !s.PlanExpiresAt.Equal(year) || s.LastPayment == nil || *s.LastPayment != first.ID {
		t.Fatalf("cuenta después del primer pago = %+v; se esperaba Amethyst hasta %s", s, year)
	}
	if p.AppliedAt == nil || p.Status != models.PlanPaymentApproved {
		t.Errorf("pago = %+v", p)
	}

	// 2. El mismo aviso otra vez (y a la vez): no suma nada.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, again, err := db.ApplyPlanPayment(ctx, first.ID, info, now); err != nil || again {
				t.Errorf("aviso repetido: applied=%v err=%v", again, err)
			}
		}()
	}
	wg.Wait()
	if s := readPlan(t, db, "paga@ejemplo.mx"); !s.PlanExpiresAt.Equal(year) {
		t.Fatalf("un aviso repetido cambió la fecha: %s", s.PlanExpiresAt)
	}

	// 3. Renueva antes de vencer: se suma a su fecha.
	second := newPlanPayment(t, db, user, "semestral")
	if _, applied, err := db.ApplyPlanPayment(ctx, second.ID, database.MPInfo{OrderID: "ORD1002", Status: "processed"}, now); err != nil || !applied {
		t.Fatalf("renovación: applied=%v err=%v", applied, err)
	}
	renewed := plans.PaidUntil(plans.Paid, &year, now, 6)
	if s := readPlan(t, db, "paga@ejemplo.mx"); !s.PlanExpiresAt.Equal(renewed) || *s.LastPayment != second.ID {
		t.Fatalf("renovación: %+v; se esperaba %s", s, renewed)
	}

	// 4. El índice único no deja anotar la misma orden de Mercado Pago en dos registros.
	third := newPlanPayment(t, db, user, "anual")
	if _, _, err := db.ApplyPlanPayment(ctx, third.ID, database.MPInfo{OrderID: "ORD1002", Status: "processed"}, now); err == nil {
		t.Error("la orden ORD1002 ya está en otro registro: debe fallar por el índice único")
	}

	// 5. Reembolso del último pago: la cuenta regresa a como estaba antes de él.
	reverted, err := db.RevertPlanPayment(ctx, second.ID, models.PlanPaymentRefunded, database.MPInfo{OrderID: "ORD1002", Status: "refunded"}, now)
	if err != nil || !reverted {
		t.Fatalf("reembolso: reverted=%v err=%v", reverted, err)
	}
	if s := readPlan(t, db, "paga@ejemplo.mx"); s.TypeClient != plans.Paid || !s.PlanExpiresAt.Equal(year) || s.LastPayment != nil {
		t.Fatalf("después del reembolso = %+v; se esperaba Amethyst hasta %s", s, year)
	}
	// El primero ya no es el último que cambió la cuenta: su reembolso no la toca.
	if reverted, err := db.RevertPlanPayment(ctx, first.ID, models.PlanPaymentRefunded, database.MPInfo{OrderID: "ORD1001", Status: "refunded"}, now); err != nil || reverted {
		t.Fatalf("reembolso de un pago que ya no es el último: reverted=%v err=%v", reverted, err)
	}
	if got, _ := db.FindPlanPayment(ctx, first.ID); got.Status != models.PlanPaymentRefunded {
		t.Errorf("el estado se anota aunque no se revierta: %q", got.Status)
	}
}

// Una cuenta gratis que paga y lo reembolsa regresa a gratis (sin fecha).
func TestRevertToFreeWithMongo(t *testing.T) {
	db := mongotest.Connect(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	user := registerUser(t, db, "gratis@ejemplo.mx")
	p := newPlanPayment(t, db, user, "semestral")
	if _, applied, err := db.ApplyPlanPayment(ctx, p.ID, database.MPInfo{OrderID: "ORD2001", Status: "processed"}, now); err != nil || !applied {
		t.Fatalf("applied=%v err=%v", applied, err)
	}
	if reverted, err := db.RevertPlanPayment(ctx, p.ID, models.PlanPaymentChargedBack, database.MPInfo{OrderID: "ORD2001", Status: "charged_back"}, now); err != nil || !reverted {
		t.Fatalf("reverted=%v err=%v", reverted, err)
	}
	if s := readPlan(t, db, "gratis@ejemplo.mx"); s.TypeClient != plans.Free || s.PlanExpiresAt != nil {
		t.Fatalf("después del contracargo = %+v; se esperaba Quartz sin fecha", s)
	}
}

// Si el aviso se cortó después de cambiar la cuenta y antes de marcar el pago, el
// siguiente aviso sólo lo marca: no suma otro periodo.
func TestApplyPlanPaymentResumesWithMongo(t *testing.T) {
	db := mongotest.Connect(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	user := registerUser(t, db, "cortado@ejemplo.mx")
	p := newPlanPayment(t, db, user, "anual")
	after := plans.PaidUntil(plans.Free, nil, now, 12)

	// Lo que dejan los pasos 1 y 2 sin el 3.
	raw := mongotest.Raw(t, db)
	if _, err := raw.Collection("plan_payments").UpdateOne(ctx, bson.M{"_id": p.ID},
		bson.M{"$set": bson.M{"status": "approved", "expiresafter": after, "mp_order_id": "ORD3001"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Collection("users").UpdateOne(ctx, bson.M{"_id": user.ID},
		bson.M{"$set": bson.M{"typeclient": plans.Paid, "planexpiresat": after, "lastplanpayment": p.ID}}); err != nil {
		t.Fatal(err)
	}

	got, applied, err := db.ApplyPlanPayment(ctx, p.ID, database.MPInfo{OrderID: "ORD3001", Status: "processed"}, now)
	if err != nil || applied || got.AppliedAt == nil {
		t.Fatalf("reanudar: applied=%v appliedat=%v err=%v", applied, got.AppliedAt, err)
	}
	if s := readPlan(t, db, "cortado@ejemplo.mx"); !s.PlanExpiresAt.Equal(after) {
		t.Fatalf("sumó otro periodo: %s; se esperaba %s", s.PlanExpiresAt, after)
	}
}
