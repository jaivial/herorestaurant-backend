package verifactu

import (
	"fmt"
	"os"
	"strings"
)

// Responsible declaration of the software producer (art. 13 RD 1007/2023,
// content in art. 15.1 Orden HAC/1177/2024). It must be readable from the
// system itself, so the backend serves it; every value comes from the
// platform configuration.
//
// Coordination id: verifactu_multitenant_v1.declaracion

// DeclarationInfo holds the fields of the declaration that are not already
// part of SistemaInformatico.
type DeclarationInfo struct {
	Components      string // d) hardware/software components and main functions
	SignatureTypes  string // g) only relevant when not used as VERI*FACTU
	ProducerAddress string // j) full postal contact address
	Place           string // l) place of signature
	Date            string // l) date of signature (as written in the signed document)
}

const defaultComponents = "Software como servicio (SaaS) alojado por el productor: servidor de aplicaciones en Go con base de datos MySQL, " +
	"backoffice web y terminal punto de venta (TPV) en navegador. Gestiona la venta en restaurante y expide facturas simplificadas y completas; " +
	"genera los registros de facturación con su huella encadenada y los remite a la AEAT por el servicio VERI*FACTU."

func declarationFromEnv() DeclarationInfo {
	return DeclarationInfo{
		Components:      envOr("VERIFACTU_SIF_COMPONENTES", defaultComponents),
		SignatureTypes:  strings.TrimSpace(os.Getenv("VERIFACTU_SIF_TIPOS_FIRMA")),
		ProducerAddress: strings.TrimSpace(os.Getenv("VERIFACTU_SIF_PRODUCTOR_DIRECCION")),
		Place:           strings.TrimSpace(os.Getenv("VERIFACTU_DR_LUGAR")),
		Date:            strings.TrimSpace(os.Getenv("VERIFACTU_DR_FECHA")),
	}
}

// DeclarationItem is one lettered item of art. 15.1.
type DeclarationItem struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value string `json:"value"`
}

// ResponsibleDeclaration is the declaration as served to users.
type ResponsibleDeclaration struct {
	Title   string            `json:"title"`
	Legal   string            `json:"legal"`
	Items   []DeclarationItem `json:"items"`
	Missing []string          `json:"missing"` // items not configured yet: not valid for production
	Text    string            `json:"text"`
}

const complianceStatement = "La persona o entidad productora hace constar que este sistema informático de facturación cumple con lo dispuesto en el " +
	"artículo 29.2.j) de la Ley 58/2003, de 17 de diciembre, General Tributaria, en el Reglamento aprobado por el Real Decreto 1007/2023, " +
	"de 5 de diciembre, en la Orden HAC/1177/2024, de 17 de octubre, y en la demás normativa de desarrollo."

// ResponsibleDeclaration renders the declaration for the configured version.
func (p Platform) ResponsibleDeclaration() ResponsibleDeclaration {
	s, d := p.System, p.Declaration
	signatures := d.SignatureTypes
	if signatures == "" && s.OnlyVerifactu {
		signatures = "No aplica: el sistema solo funciona como VERI*FACTU y no firma los registros."
	}
	siNo := func(v bool) string {
		if v {
			return "Sí"
		}
		return "No"
	}
	place := strings.TrimSpace(strings.Trim(d.Place+", "+d.Date, ", "))
	if d.Place == "" || d.Date == "" {
		place = ""
	}
	items := []DeclarationItem{
		{"a", "Nombre del sistema informático", s.SystemName},
		{"b", "Código identificador del sistema informático", s.SystemID},
		{"c", "Identificador completo de la versión", s.Version},
		{"d", "Componentes hardware y software, descripción y funcionalidades principales", d.Components},
		{"e", "Se ha producido para funcionar exclusivamente como VERI*FACTU", siNo(s.OnlyVerifactu)},
		{"f", "Permite ser usado por varios obligados tributarios o por un usuario para varios obligados", siNo(s.MultiTaxpayer)},
		{"g", "Tipos de firma de los registros si no se usa como VERI*FACTU", signatures},
		{"h", "Nombre o razón social de la persona o entidad productora", s.Producer.Name},
		{"i", "NIF de la persona o entidad productora", s.Producer.NIF},
		{"j", "Dirección postal completa de contacto de la productora", d.ProducerAddress},
		{"k", "Declaración de cumplimiento", complianceStatement},
		{"l", "Fecha y lugar de suscripción", place},
	}
	out := ResponsibleDeclaration{
		Title: "Declaración responsable del sistema informático de facturación",
		Legal: "Artículo 13 del Real Decreto 1007/2023 y artículo 15.1 de la Orden HAC/1177/2024",
		Items: items, Missing: []string{},
	}
	var b strings.Builder
	b.WriteString(out.Title + "\n" + out.Legal + "\n\n")
	for _, it := range items {
		if it.Value == "" {
			out.Missing = append(out.Missing, it.Key)
		}
		fmt.Fprintf(&b, "%s) %s: %s\n", it.Key, it.Label, it.Value)
	}
	out.Text = b.String()
	return out
}
