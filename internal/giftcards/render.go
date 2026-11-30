package giftcards

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"

	"github.com/go-pdf/fpdf"
	"github.com/skip2/go-qrcode"
	"golang.org/x/image/font"
	"golang.org/x/image/font/basicfont"
	"golang.org/x/image/math/fixed"
)

// QRPNG renders the QR that encodes the card URL.
func QRPNG(url string, size int) ([]byte, error) {
	return qrcode.Encode(url, qrcode.Medium, size)
}

// Money formats cents as "12,50 €".
func Money(cents int, currency string) string {
	sym := currency
	if strings.EqualFold(currency, "EUR") {
		sym = "€"
	}
	return fmt.Sprintf("%d,%02d %s", cents/100, cents%100, sym)
}

var (
	inkColor   = color.RGBA{0x1f, 0x1b, 0x16, 0xff}
	paperColor = color.RGBA{0xfb, 0xf7, 0xf0, 0xff}
	cardColor  = color.RGBA{0xff, 0xff, 0xff, 0xff}
)

func drawText(img draw.Image, x, y int, s string) {
	d := &font.Drawer{Dst: img, Src: image.NewUniform(inkColor), Face: basicfont.Face7x13, Dot: fixed.P(x, y)}
	d.DrawString(asciiFold(s))
}

// asciiFold keeps the bitmap font legible with Spanish text.
func asciiFold(s string) string {
	return strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ñ", "n", "Á", "A", "É", "E", "Í", "I", "Ó", "O", "Ú", "U", "Ñ", "N", "€", "EUR", "·", "-").Replace(s)
}

// SummaryPNG draws every card (QR + code + product) on one shareable image.
func SummaryPNG(brand string, o *Order, cards []*Card) ([]byte, error) {
	const cw, ch, qr, pad = 300, 380, 240, 20
	cols := 2
	if len(cards) == 1 {
		cols = 1
	}
	rows := (len(cards) + cols - 1) / cols
	w, h := pad+cols*(cw+pad), 90+rows*(ch+pad)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(img, img.Bounds(), image.NewUniform(paperColor), image.Point{}, draw.Src)
	drawText(img, pad, 34, brand+" - Tarjetas regalo")
	drawText(img, pad, 58, fmt.Sprintf("Pedido %s - %d personas", o.Number, o.PeopleTotal))
	for i, c := range cards {
		x, y := pad+(i%cols)*(cw+pad), 80+(i/cols)*(ch+pad)
		draw.Draw(img, image.Rect(x, y, x+cw, y+ch), image.NewUniform(cardColor), image.Point{}, draw.Src)
		if b, err := QRPNG(c.QRURL, qr); err == nil {
			if q, err := png.Decode(bytes.NewReader(b)); err == nil {
				draw.Draw(img, image.Rect(x+(cw-qr)/2, y+10, x+(cw+qr)/2, y+10+qr), q, image.Point{}, draw.Src)
			}
		}
		drawText(img, x+16, y+qr+40, c.Code)
		drawText(img, x+16, y+qr+62, c.ProductName)
		drawText(img, x+16, y+qr+84, fmt.Sprintf("%d personas - caduca %s", c.PeoplePerCard, c.ExpiresAt[:10]))
	}
	var buf bytes.Buffer
	err := png.Encode(&buf, img)
	return buf.Bytes(), err
}

// ReceiptPDF renders the purchase receipt with one QR per card.
func ReceiptPDF(brand string, o *Order, cards []*Card, conditions string) ([]byte, error) {
	pdf := fpdf.New("P", "mm", "A4", "")
	tr := pdf.UnicodeTranslatorFromDescriptor("")
	pdf.SetMargins(18, 18, 18)
	pdf.AddPage()
	pdf.SetFont("Helvetica", "B", 18)
	pdf.CellFormat(0, 10, tr(brand+" · Tarjetas regalo"), "", 1, "L", false, 0, "")
	pdf.SetFont("Helvetica", "", 11)
	pdf.CellFormat(0, 7, tr(fmt.Sprintf("Pedido %s · %s", o.Number, o.CreatedAt[:10])), "", 1, "L", false, 0, "")
	pdf.CellFormat(0, 7, tr("Comprador: "+o.BuyerName+" <"+o.BuyerEmail+">"), "", 1, "L", false, 0, "")
	pdf.Ln(3)
	pdf.SetFont("Helvetica", "B", 11)
	pdf.CellFormat(100, 8, tr("Producto"), "B", 0, "L", false, 0, "")
	pdf.CellFormat(20, 8, "Uds.", "B", 0, "R", false, 0, "")
	pdf.CellFormat(0, 8, "Importe", "B", 1, "R", false, 0, "")
	pdf.SetFont("Helvetica", "", 11)
	for _, it := range o.Items {
		pdf.CellFormat(100, 7, tr(it.ProductName), "", 0, "L", false, 0, "")
		pdf.CellFormat(20, 7, fmt.Sprint(it.Quantity), "", 0, "R", false, 0, "")
		pdf.CellFormat(0, 7, tr(Money(it.Quantity*it.UnitPriceCents, o.Currency)), "", 1, "R", false, 0, "")
	}
	pdf.SetFont("Helvetica", "B", 12)
	pdf.CellFormat(0, 9, tr("Total (IVA incl.): "+Money(o.TotalCents, o.Currency)), "T", 1, "R", false, 0, "")
	pdf.Ln(4)
	for i, c := range cards {
		if pdf.GetY() > 235 {
			pdf.AddPage()
		}
		y := pdf.GetY()
		if b, err := QRPNG(c.QRURL, 256); err == nil {
			name := fmt.Sprintf("qr%d", i)
			pdf.RegisterImageOptionsReader(name, fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(b))
			pdf.ImageOptions(name, 18, y, 38, 38, false, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
		}
		pdf.SetXY(60, y+4)
		pdf.SetFont("Helvetica", "B", 13)
		pdf.CellFormat(0, 7, c.Code, "", 2, "L", false, 0, "")
		pdf.SetFont("Helvetica", "", 10)
		pdf.CellFormat(0, 6, tr(fmt.Sprintf("%s · %d personas", c.ProductName, c.PeoplePerCard)), "", 2, "L", false, 0, "")
		pdf.CellFormat(0, 6, tr("Válida hasta "+c.ExpiresAt[:10]), "", 2, "L", false, 0, "")
		pdf.SetY(y + 42)
	}
	if strings.TrimSpace(conditions) != "" {
		pdf.SetFont("Helvetica", "B", 11)
		pdf.CellFormat(0, 8, "Condiciones", "", 1, "L", false, 0, "")
		pdf.SetFont("Helvetica", "", 9)
		pdf.MultiCell(0, 5, tr(conditions), "", "L", false)
	}
	var buf bytes.Buffer
	err := pdf.Output(&buf)
	return buf.Bytes(), err
}
