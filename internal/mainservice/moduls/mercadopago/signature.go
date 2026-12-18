package mercadopago

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// VerifySignature revisa la firma del webhook (header x-signature) con la clave secreta
// de la aplicación de Mercado Pago (MP_WEBHOOK_SECRET).
//
// x-signature trae «ts=<marca de tiempo>,v1=<firma>». La firma es HMAC-SHA256 (en
// hexadecimal) de este texto, armado con lo que llegó en la notificación:
//
//	id:<data.id>;request-id:<x-request-id>;ts:<ts>;
//
// data.id es el de los parámetros de la URL. La documentación general de webhooks pide
// pasarlo a minúsculas si es alfanumérico, pero el SDK oficial de Go (pkg/webhook) lo usa
// tal como llega y advierte que cambiarlo invalida la firma; los ids de Orders traen
// mayúsculas (ORD…). Se aceptan las dos formas: las dos se comprueban contra la clave
// secreta, así que no se debilita nada. Si no llegó x-request-id, esa parte se omite.
//
// No revisa qué tan vieja es la marca de tiempo: aunque alguien repitiera una
// notificación auténtica, el backend consulta el pago en el API y cada pago se aplica
// una sola vez.
func VerifySignature(secret, xSignature, xRequestID, dataID string) bool {
	if secret == "" || xSignature == "" || dataID == "" {
		return false
	}
	var ts, v1 string
	for _, part := range strings.Split(xSignature, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "ts":
			ts = strings.TrimSpace(value)
		case "v1":
			v1 = strings.TrimSpace(value)
		}
	}
	if ts == "" || v1 == "" {
		return false
	}
	got, err := hex.DecodeString(v1)
	if err != nil {
		return false
	}
	if hmac.Equal(got, Sign(secret, xRequestID, dataID, ts)) {
		return true
	}
	lower := strings.ToLower(dataID)
	return lower != dataID && hmac.Equal(got, Sign(secret, xRequestID, lower, ts))
}

// Sign calcula la firma esperada (bytes) con data.id tal cual. La usan VerifySignature y las pruebas.
func Sign(secret, xRequestID, dataID, ts string) []byte {
	var manifest strings.Builder
	manifest.WriteString("id:" + dataID + ";")
	if xRequestID != "" {
		manifest.WriteString("request-id:" + xRequestID + ";")
	}
	manifest.WriteString("ts:" + ts + ";")
	return signRaw(secret, manifest.String())
}

func signRaw(secret, manifest string) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(manifest))
	return mac.Sum(nil)
}
