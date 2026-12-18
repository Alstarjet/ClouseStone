package plans

import (
	"testing"
	"time"
)

func mx(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestPaidUntil(t *testing.T) {
	now := mx("2026-12-18T12:00:00-06:00")
	future := mx("2027-03-10T23:59:59-06:00")
	past := mx("2026-12-01T23:59:59-06:00")

	cases := []struct {
		name    string
		plan    string
		current *time.Time
		now     time.Time
		months  int
		want    string
	}{
		{"gratis: desde hoy", Free, nil, now, 12, "2027-12-18T23:59:59-06:00"},
		{"gratis con fecha vieja: desde hoy", Free, &past, now, 6, "2027-06-18T23:59:59-06:00"},
		{"de pago vigente: se suma a su fecha", Paid, &future, now, 12, "2028-03-10T23:59:59-06:00"},
		{"de pago vencido (gracia): desde hoy, sin cobrar la gracia", Paid, &past, now, 6, "2027-06-18T23:59:59-06:00"},
		{"de pago sin fecha: desde hoy", Paid, nil, now, 12, "2027-12-18T23:59:59-06:00"},
		{"de noche en UTC todavía es el día anterior en México", Free, nil, mx("2026-12-19T03:00:00Z"), 12, "2027-12-18T23:59:59-06:00"},
		{"31 de agosto + 6 meses cae en el último de febrero", Free, nil, mx("2027-08-31T10:00:00-06:00"), 6, "2028-02-29T23:59:59-06:00"},
		{"31 de marzo + 6 meses = 30 de septiembre", Free, nil, mx("2027-03-31T10:00:00-06:00"), 6, "2027-09-30T23:59:59-06:00"},
	}
	for _, c := range cases {
		got := PaidUntil(c.plan, c.current, c.now, c.months)
		if !got.Equal(mx(c.want)) {
			t.Errorf("%s: %s; se esperaba %s", c.name, got.Format(time.RFC3339), c.want)
		}
		if got.Location() != time.UTC {
			t.Errorf("%s: debe regresar UTC (como lo guarda Mongo)", c.name)
		}
	}
}

func TestPeriods(t *testing.T) {
	for key, want := range map[string]struct {
		months int
		price  float64
	}{"anual": {12, 580}, "semestral": {6, 348}} {
		p, ok := PeriodFor(key)
		if !ok || p.Months != want.months || p.Price != want.price || p.Key != key {
			t.Errorf("PeriodFor(%q) = %+v, %v", key, p, ok)
		}
	}
	if _, ok := PeriodFor("mensual"); ok {
		t.Error("un periodo que no se vende no debe existir")
	}
}
