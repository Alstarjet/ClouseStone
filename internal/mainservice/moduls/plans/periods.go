package plans

import "time"

// Period es un periodo del plan de pago que se puede comprar desde la app
// (POST /payments/checkout). El precio lo decide el backend: el cliente sólo manda la
// clave ("anual" o "semestral"). Mismos valores que la consola gluzie-admin
// (PERIODOS_DE_PAGO en app/planes.ts).
type Period struct {
	Key    string
	Name   string // lo que ve la persona en Mercado Pago
	Months int
	Price  float64 // pesos mexicanos (MXN), IVA incluido
}

// Periods son los periodos que se venden, por clave.
var Periods = map[string]Period{
	"anual":     {Key: "anual", Name: "Gluzie — plan de pago 1 año", Months: 12, Price: 580},
	"semestral": {Key: "semestral", Name: "Gluzie — plan de pago 6 meses", Months: 6, Price: 348},
}

// PeriodFor regresa el periodo de esa clave, o false si no existe.
func PeriodFor(key string) (Period, bool) {
	p, ok := Periods[key]
	return p, ok
}

// mexico es la hora de la Ciudad de México. Sin horario de verano desde 2022, así
// que es fija (UTC-6), igual que la consola (ISODate("…T23:59:59-06:00")).
var mexico = time.FixedZone("America/Mexico_City", -6*60*60)

// PaidUntil dice hasta cuándo queda pagado el plan al comprar un periodo de `months`
// meses: el fin del día (23:59:59, Ciudad de México) de la fecha base + los meses.
//
//   - Si la cuenta ya es de pago y todavía no vence, la base es su vencimiento: renovar
//     antes no le quita días.
//   - Si no (gratis, vencida aunque el barrido aún no la baje, o de pago sin fecha), la
//     base es hoy: los días de gracia no se cobran.
//
// Si el mes de llegada no tiene ese día (31 de agosto + 6 meses), cae en el último día
// del mes. Es la misma regla que vencimientosDePago de la consola.
func PaidUntil(typeclient string, current *time.Time, now time.Time, months int) time.Time {
	base := now
	if typeclient == Paid && current != nil && current.After(now) {
		base = *current
	}
	y, m, d := base.In(mexico).Date()
	target := time.Date(y, m+time.Month(months), 1, 0, 0, 0, 0, mexico)
	last := target.AddDate(0, 1, -1).Day()
	if d > last {
		d = last
	}
	return time.Date(target.Year(), target.Month(), d, 23, 59, 59, 0, mexico).UTC()
}
