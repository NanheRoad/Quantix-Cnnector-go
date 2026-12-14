package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
)

func buildBTXML(templatePath, printerName string, copies int, jobCode string, payload map[string]any) (string, error) {
	var b strings.Builder
	writeBTXMLHeader(&b)
	writeBTXMLCommand(&b, templatePath, printerName, copies, jobCode, payload)
	b.WriteString("</XMLScript>\n")
	return b.String(), nil
}

func buildBatchBTXML(templatePath, printerName string, copies int, jobCode string, payload map[string]any) (string, int, error) {
	raw, ok := payload["labels"].([]any)
	if !ok || len(raw) == 0 {
		return "", 0, errors.New("payload.labels 必须是非空数组")
	}
	var b strings.Builder
	writeBTXMLHeader(&b)
	for i, entry := range raw {
		label, _ := entry.(map[string]any)
		sequence, _ := label["sequence"].(float64)
		if sequence != float64(i+1) {
			return "", 0, fmt.Errorf("第 %d 条标签的 sequence 必须为 %d", i+1, i+1)
		}
		namedData, _ := label["named_data"].(map[string]any)
		if len(namedData) == 0 {
			return "", 0, fmt.Errorf("第 %d 条标签的 named_data 必须是非空对象", i+1)
		}
		if barcode, ok := namedData["barcode"].(string); ok && strings.TrimSpace(barcode) == "" {
			return "", 0, fmt.Errorf("第 %d 条标签缺少包装码", i+1)
		}
		for name, value := range namedData {
			if _, ok := value.(string); !ok || strings.TrimSpace(name) == "" {
				return "", 0, fmt.Errorf("第 %d 条标签的 named_data 必须由非空字段名和字符串值组成", i+1)
			}
		}
		writeBTXMLCommand(&b, templatePath, printerName, copies, fmt.Sprintf("%s-%04d", jobCode, i+1), namedData)
	}
	b.WriteString("</XMLScript>\n")
	return b.String(), len(raw), nil
}

func writeBTXMLHeader(b *strings.Builder) {
	b.WriteString("<?xml version=\"1.0\" encoding=\"utf-8\"?>\n")
	b.WriteString("<XMLScript Version=\"2.0\">\n")
}

func writeBTXMLCommand(b *strings.Builder, templatePath, printerName string, copies int, jobCode string, payload map[string]any) {
	b.WriteString("  <Command Name=\"")
	b.WriteString(xmlEscape(jobCode))
	b.WriteString("\">\n")
	b.WriteString("    <Print>\n")
	b.WriteString("      <Format>")
	b.WriteString(xmlEscape(templatePath))
	b.WriteString("</Format>\n")
	b.WriteString("      <PrintSetup>\n")
	if strings.TrimSpace(printerName) != "" {
		b.WriteString("        <Printer>")
		b.WriteString(xmlEscape(printerName))
		b.WriteString("</Printer>\n")
	}
	if copies <= 0 {
		copies = 1
	}
	b.WriteString(fmt.Sprintf("        <IdenticalCopiesOfLabel>%d</IdenticalCopiesOfLabel>\n", copies))
	b.WriteString("      </PrintSetup>\n")
	for key, value := range payload {
		b.WriteString("      <NamedSubString Name=\"")
		b.WriteString(xmlEscape(strings.TrimSpace(key)))
		b.WriteString("\">\n")
		b.WriteString("        <Value>")
		b.WriteString(xmlEscape(fmt.Sprintf("%v", value)))
		b.WriteString("</Value>\n")
		b.WriteString("      </NamedSubString>\n")
	}
	b.WriteString("    </Print>\n")
	b.WriteString("  </Command>\n")
}

func xmlEscape(v string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(v))
	return buf.String()
}
