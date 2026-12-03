package web

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"
)

type Query struct {
	SQL  string
	Args []any
	Nest []string
}
type summary struct {
	table   string
	groups  []string
	sample  string
	columns []string
}

func sum(column string, alias ...string) string {
	name := column
	if len(alias) > 0 {
		name = alias[0]
	}
	return "SUM(`" + column + "`) AS `" + name + "`"
}
func sums(columns ...string) []string {
	out := make([]string, len(columns))
	for i, c := range columns {
		out[i] = sum(c)
	}
	return out
}

var hostGroups = []string{"tld", "country", "type"}
var summaries = map[string]summary{
	"hosts":     {"HostData", hostGroups, "hosts", []string{sum("hosts"), "SUM(hosts6) + SUM(dualstack) AS hosts6"}},
	"domains":   {"DomainPenetration", []string{"tld", "country"}, "domains", sums("domains", "domains6", "www", "ns", "mx", "ntp")},
	"reach":     {"Reachability", []string{"tld", "country", "service"}, "hosts4", sums("hosts4", "hosts6", "reach4", "reach6")},
	"dualstack": {"HostData", hostGroups, "hosts", sums("hosts", "hosts4", "hosts6", "dualstack", "noip")},
	"ping":      {"HostData", hostGroups, "hosts", append([]string{sum("pinghosts", "hosts")}, sums("faster", "ping4", "ping6", "hosts4", "hosts6", "dualstack")...)},
	"path":      {"HostData", hostGroups, "hosts", append([]string{sum("pathhosts", "hosts")}, append(sums("fewer", "hops4", "hops6"), "1.0 * SUM(hops6) / NULLIF(SUM(hops4), 0) AS hopratio")...)},
	"country":   {"HostData", hostGroups, "hosts", append([]string{sum("hosts"), sum("hosts4"), "SUM(hosts6) + SUM(dualstack) AS hosts6", sum("hosts6", "hosts6only")}, sums("dualstack", "noip", "pinghosts", "faster", "ping4", "ping6", "pathhosts", "fewer", "hops4", "hops6")...)},
}

func one(values url.Values, key string) (string, bool, error) {
	v, ok := values[key]
	if !ok {
		return "", false, nil
	}
	if len(v) != 1 || len(v[0]) == 0 {
		return "", true, fmt.Errorf("invalid %s filter", key)
	}
	return v[0], true, nil
}
func dateFilters(values url.Values, conditions *[]string, args *[]any) error {
	dates := map[string]string{}
	for _, item := range []struct{ key, op string }{{"from", ">="}, {"to", "<="}} {
		v, ok, err := one(values, item.key)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if _, err = time.Parse("2006-01-02", v); err != nil {
			return fmt.Errorf("%s must use YYYY-MM-DD", item.key)
		}
		dates[item.key] = v
		*conditions = append(*conditions, "`date` "+item.op+" ?")
		*args = append(*args, v)
	}
	if dates["from"] != "" && dates["to"] != "" && dates["from"] > dates["to"] {
		return fmt.Errorf("from must not be after to")
	}
	return nil
}

func BuildSummary(resource, group, country string, filters url.Values) (Query, error) {
	spec, ok := summaries[resource]
	if !ok {
		return Query{}, fmt.Errorf("invalid summary")
	}
	columns := append([]string{"`date`"}, spec.columns...)
	groups := []string{"`date`"}
	nest := []string{"date"}
	var conditions []string
	var args []any
	if group != "" {
		if !slices.Contains(spec.groups, group) {
			return Query{}, fmt.Errorf("invalid grouping for this summary")
		}
		columns = append(columns, "`"+group+"`")
		groups = append(groups, "`"+group+"`")
		nest = append(nest, group)
	}
	if country != "" {
		if len(country) != 2 || !asciiLetters(country) {
			return Query{}, fmt.Errorf("country must be a two-letter country code")
		}
		conditions = append(conditions, "`country` = ?")
		args = append(args, strings.ToUpper(country))
	}
	for _, item := range []struct{ key, column string }{{"types", "type"}, {"tlds", "tld"}} {
		value, present, err := one(filters, item.key)
		if err != nil {
			return Query{}, err
		}
		if !present {
			continue
		}
		if item.key == "types" && spec.table != "HostData" {
			return Query{}, fmt.Errorf("types are not supported for this summary")
		}
		items := strings.Split(value, ",")
		if len(items) > 1024 {
			return Query{}, fmt.Errorf("too many %s filters", item.key)
		}
		for _, v := range items {
			if v == "" || len(v) > 253 {
				return Query{}, fmt.Errorf("invalid %s filter", item.key)
			}
		}
		conditions = append(conditions, "`"+item.column+"` IN ("+strings.TrimSuffix(strings.Repeat("?,", len(items)), ",")+")")
		for _, v := range items {
			args = append(args, v)
		}
	}
	if err := dateFilters(filters, &conditions, &args); err != nil {
		return Query{}, err
	}
	text := "SELECT " + strings.Join(columns, ", ") + " FROM `" + spec.table + "`"
	if len(conditions) > 0 {
		text += " WHERE " + strings.Join(conditions, " AND ")
	}
	text += " GROUP BY " + strings.Join(groups, ", ")
	value, present, err := one(filters, "min-sample")
	if err != nil {
		return Query{}, err
	}
	if present {
		for _, r := range value {
			if r < '0' || r > '9' {
				return Query{}, fmt.Errorf("min-sample must be a non-negative integer")
			}
		}
		n, err := strconv.ParseUint(value, 10, 53)
		if err != nil {
			return Query{}, fmt.Errorf("min-sample must be a non-negative safe integer")
		}
		text += " HAVING `" + spec.sample + "` >= ?"
		args = append(args, int64(n))
	}
	text += " ORDER BY " + strings.Join(groups, ", ")
	return Query{text, args, nest}, nil
}

func BuildDomain(domain string, filters url.Values) (Query, error) {
	domain = strings.TrimSuffix(strings.ToLower(domain), ".")
	ascii, err := idna.Lookup.ToASCII(domain)
	if err != nil || len(ascii) == 0 || len(ascii) > 253 || strings.ContainsAny(ascii, "/\\\x00 \t\r\n") {
		return Query{}, fmt.Errorf("invalid domain")
	}
	conditions := []string{"domain = ?"}
	args := []any{ascii}
	if err = dateFilters(filters, &conditions, &args); err != nil {
		return Query{}, err
	}
	return Query{"SELECT * FROM Domains WHERE " + strings.Join(conditions, " AND ") + " ORDER BY date", args, []string{"date", "domain"}}, nil
}
func BuildSearch(prefix string) (Query, error) {
	if len(prefix) == 0 || len(prefix) > 253 || strings.ContainsAny(prefix, "/\\\x00\r\n") {
		return Query{}, fmt.Errorf("invalid search prefix")
	}
	prefix = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(strings.ToLower(prefix))
	return Query{"SELECT DISTINCT domain FROM Domains WHERE domain LIKE ? ESCAPE '!' ORDER BY domain LIMIT 20", []any{prefix + "%"}, nil}, nil
}
func asciiLetters(v string) bool {
	for _, r := range v {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z') {
			return false
		}
	}
	return true
}
