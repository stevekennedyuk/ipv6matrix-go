package web

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html/template"
	"mime"
	"sort"
	"strconv"
	"strings"
)

func jsonResult(result Result, nest []string) any {
	if len(nest) == 0 {
		if len(result.Columns) == 1 && result.Columns[0] != "error" {
			values := make([]any, len(result.Rows))
			for i, row := range result.Rows {
				values[i] = row[result.Columns[0]]
			}
			return values
		}
		return result.Rows
	}
	out := map[string]any{}
	for _, row := range result.Rows {
		current := out
		for i, column := range nest {
			key := fmt.Sprint(row[column])
			if i == len(nest)-1 {
				leaf := map[string]any{}
				for name, value := range row {
					if !contains(nest, name) {
						leaf[name] = value
					}
				}
				current[key] = leaf
			} else {
				if current[key] == nil {
					current[key] = map[string]any{}
				}
				current = current[key].(map[string]any)
			}
		}
	}
	return out
}
func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

var tableTemplate = template.Must(template.New("table").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>IPv6 Matrix data</title></head><body><table><thead><tr>{{range .Columns}}<th>{{.}}</th>{{end}}</tr></thead><tbody>{{range $row := .Rows}}<tr>{{range $.Columns}}<td>{{index $row .}}</td>{{end}}</tr>{{end}}</tbody></table></body></html>`))

func render(format string, result Result, nest []string) ([]byte, string, error) {
	var buffer bytes.Buffer
	switch format {
	case "json":
		encoder := json.NewEncoder(&buffer)
		if err := encoder.Encode(jsonResult(result, nest)); err != nil {
			return nil, "", err
		}
		return buffer.Bytes(), "application/json; charset=utf-8", nil
	case "csv":
		writer := csv.NewWriter(&buffer)
		if err := writer.Write(result.Columns); err != nil {
			return nil, "", err
		}
		for _, row := range result.Rows {
			record := make([]string, len(result.Columns))
			for i, column := range result.Columns {
				if row[column] != nil {
					record[i] = fmt.Sprint(row[column])
				}
			}
			if err := writer.Write(record); err != nil {
				return nil, "", err
			}
		}
		writer.Flush()
		return buffer.Bytes(), "text/csv; charset=utf-8", writer.Error()
	case "html":
		err := tableTemplate.Execute(&buffer, result)
		return buffer.Bytes(), "text/html; charset=utf-8", err
	case "xml":
		buffer.WriteString(xml.Header)
		enc := xml.NewEncoder(&buffer)
		root := xml.StartElement{Name: xml.Name{Local: "response"}}
		if err := enc.EncodeToken(root); err != nil {
			return nil, "", err
		}
		for _, row := range result.Rows {
			element := xml.StartElement{Name: xml.Name{Local: "row"}}
			if err := enc.EncodeToken(element); err != nil {
				return nil, "", err
			}
			for _, column := range result.Columns {
				v := ""
				if row[column] != nil {
					v = fmt.Sprint(row[column])
				}
				if err := enc.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: column}}); err != nil {
					return nil, "", err
				}
			}
			if err := enc.EncodeToken(element.End()); err != nil {
				return nil, "", err
			}
		}
		if err := enc.EncodeToken(root.End()); err != nil {
			return nil, "", err
		}
		err := enc.Flush()
		return buffer.Bytes(), "application/xml; charset=utf-8", err
	default:
		return nil, "", fmt.Errorf("unsupported format")
	}
}

func negotiate(header string) (string, bool) {
	if strings.TrimSpace(header) == "" {
		return "json", true
	}
	candidates := []struct{ mime, format string }{{"application/json", "json"}, {"application/xml", "xml"}, {"text/xml", "xml"}, {"text/html", "html"}, {"text/csv", "csv"}, {"text/plain", "csv"}}
	type choice struct {
		format   string
		q        float64
		priority int
	}
	var choices []choice
	for rank, candidate := range candidates {
		specificity := -1
		quality := 0.0
		for _, item := range strings.Split(header, ",") {
			media, params, err := mime.ParseMediaType(strings.TrimSpace(item))
			if err != nil {
				continue
			}
			q := 1.0
			if raw, ok := params["q"]; ok {
				q, err = strconv.ParseFloat(raw, 64)
				if err != nil || q < 0 || q > 1 {
					continue
				}
			}
			match := -1
			if media == candidate.mime {
				match = 2
			} else if media == strings.Split(candidate.mime, "/")[0]+"/*" {
				match = 1
			} else if media == "*/*" {
				match = 0
			}
			if match > specificity {
				specificity, quality = match, q
			}
		}
		if quality > 0 {
			choices = append(choices, choice{candidate.format, quality, rank})
		}
	}
	sort.SliceStable(choices, func(i, j int) bool {
		if choices[i].q == choices[j].q {
			return choices[i].priority < choices[j].priority
		}
		return choices[i].q > choices[j].q
	})
	if len(choices) == 0 {
		return "", false
	}
	return choices[0].format, true
}
