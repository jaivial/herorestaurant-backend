package verifactu

import (
	"bytes"
	"encoding/xml"
	"strings"
)

const (
	nsSoapEnv = "http://schemas.xmlsoap.org/soap/envelope/"
	nsSumLR   = "https://www2.agenciatributaria.gob.es/static_files/common/internet/dep/aplicaciones/es/aeat/tike/cont/ws/SuministroLR.xsd"
	nsSumInfo = "https://www2.agenciatributaria.gob.es/static_files/common/internet/dep/aplicaciones/es/aeat/tike/cont/ws/SuministroInformacion.xsd"
)

// BuildRegFactuEnvelope returns the SOAP request for RegFactuSistemaFacturacion
// with one RegistroAlta per record (max 1000 per call). Element order follows
// SuministroInformacion.xsd; the schema is order sensitive.
func BuildRegFactuEnvelope(taxpayer Party, sys SystemInfo, records []AltaRecord) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	b.WriteString(`<soapenv:Envelope xmlns:soapenv="` + nsSoapEnv + `" xmlns:sum="` + nsSumLR + `" xmlns:sum1="` + nsSumInfo + `">`)
	b.WriteString(`<soapenv:Header/><soapenv:Body><sum:RegFactuSistemaFacturacion>`)
	b.WriteString(`<sum:Cabecera><sum1:ObligadoEmision>`)
	el(&b, "NombreRazon", taxpayer.Name)
	el(&b, "NIF", taxpayer.NIF)
	// Cabecera.Representante is deliberately omitted: it is only for an
	// adviser who generates the records, never the software company. The
	// submitter (tenant or social collaborator) is identified by the TLS
	// certificate (verifactu_multitenant_v1).
	b.WriteString(`</sum1:ObligadoEmision></sum:Cabecera>`)
	for _, r := range records {
		b.WriteString(`<sum:RegistroFactura><sum1:RegistroAlta>`)
		el(&b, "IDVersion", "1.0")
		b.WriteString(`<sum1:IDFactura>`)
		el(&b, "IDEmisorFactura", r.IssuerNIF)
		el(&b, "NumSerieFactura", r.Number)
		el(&b, "FechaExpedicionFactura", FormatDate(r.IssueDate))
		b.WriteString(`</sum1:IDFactura>`)
		el(&b, "NombreRazonEmisor", r.IssuerName)
		el(&b, "TipoFactura", r.InvoiceType)
		el(&b, "DescripcionOperacion", r.Description)
		b.WriteString(`<sum1:Desglose>`)
		for _, l := range r.Lines {
			b.WriteString(`<sum1:DetalleDesglose>`)
			el(&b, "Impuesto", "01")              // IVA
			el(&b, "ClaveRegimen", "01")          // régimen general
			el(&b, "CalificacionOperacion", "S1") // sujeta y no exenta
			el(&b, "TipoImpositivo", FormatCents(l.RateBasisPoints))
			el(&b, "BaseImponibleOimporteNoSujeto", FormatCents(l.BaseCents))
			el(&b, "CuotaRepercutida", FormatCents(l.TaxCents))
			b.WriteString(`</sum1:DetalleDesglose>`)
		}
		b.WriteString(`</sum1:Desglose>`)
		el(&b, "CuotaTotal", FormatCents(r.TotalTaxCents()))
		el(&b, "ImporteTotal", FormatCents(r.TotalCents()))
		b.WriteString(`<sum1:Encadenamiento>`)
		if r.Previous.IsZero() {
			el(&b, "PrimerRegistro", "S")
		} else {
			b.WriteString(`<sum1:RegistroAnterior>`)
			el(&b, "IDEmisorFactura", r.Previous.IssuerNIF)
			el(&b, "NumSerieFactura", r.Previous.Number)
			el(&b, "FechaExpedicionFactura", FormatDate(r.Previous.IssueDate))
			el(&b, "Huella", r.Previous.Huella)
			b.WriteString(`</sum1:RegistroAnterior>`)
		}
		b.WriteString(`</sum1:Encadenamiento>`)
		b.WriteString(`<sum1:SistemaInformatico>`)
		el(&b, "NombreRazon", sys.Producer.Name)
		el(&b, "NIF", sys.Producer.NIF)
		el(&b, "NombreSistemaInformatico", sys.SystemName)
		el(&b, "IdSistemaInformatico", sys.SystemID)
		el(&b, "Version", sys.Version)
		el(&b, "NumeroInstalacion", sys.InstallationNumber)
		el(&b, "TipoUsoPosibleSoloVerifactu", yesNo(sys.OnlyVerifactu))
		el(&b, "TipoUsoPosibleMultiOT", yesNo(sys.MultiTaxpayer))
		el(&b, "IndicadorMultiplesOT", yesNo(sys.MultipleTaxpayers))
		b.WriteString(`</sum1:SistemaInformatico>`)
		el(&b, "FechaHoraHusoGenRegistro", FormatTimestamp(r.GeneratedAt))
		el(&b, "TipoHuella", "01") // SHA-256
		el(&b, "Huella", r.Huella)
		b.WriteString(`</sum1:RegistroAlta></sum:RegistroFactura>`)
	}
	b.WriteString(`</sum:RegFactuSistemaFacturacion></soapenv:Body></soapenv:Envelope>`)
	return []byte(b.String())
}

func el(b *strings.Builder, name, value string) {
	b.WriteString("<sum1:" + name + ">")
	var esc bytes.Buffer
	_ = xml.EscapeText(&esc, []byte(value))
	b.Write(esc.Bytes())
	b.WriteString("</sum1:" + name + ">")
}

func yesNo(v bool) string {
	if v {
		return "S"
	}
	return "N"
}

// Response is the useful part of RespuestaRegFactuSistemaFacturacion. Tags
// match by local name, so the tikR/tik namespace prefixes do not matter.
type Response struct {
	CSV          string         `xml:"Body>RespuestaRegFactuSistemaFacturacion>CSV"`
	WaitSeconds  int            `xml:"Body>RespuestaRegFactuSistemaFacturacion>TiempoEsperaEnvio"`
	Status       string         `xml:"Body>RespuestaRegFactuSistemaFacturacion>EstadoEnvio"` // Correcto | ParcialmenteCorrecto | Incorrecto
	Lines        []ResponseLine `xml:"Body>RespuestaRegFactuSistemaFacturacion>RespuestaLinea"`
	FaultCode    string         `xml:"Body>Fault>faultcode"`
	FaultMessage string         `xml:"Body>Fault>faultstring"`
}

// ResponseLine is one RespuestaLinea (one per record sent).
type ResponseLine struct {
	Number       string `xml:"IDFactura>NumSerieFactura"`
	Status       string `xml:"EstadoRegistro"` // Correcto | AceptadoConErrores | Incorrecto
	ErrorCode    string `xml:"CodigoErrorRegistro"`
	ErrorMessage string `xml:"DescripcionErrorRegistro"`
}

// ParseResponse decodes a SOAP response or fault.
func ParseResponse(body []byte) (Response, error) {
	var r Response
	err := xml.Unmarshal(body, &r)
	return r, err
}
