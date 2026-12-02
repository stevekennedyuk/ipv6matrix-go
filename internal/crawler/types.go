package crawler

import "context"

const NA = "n/a"

type Job struct {
	Type, Domain, Host, TLD string
	Priority                int
}
type SOA struct {
	Host, TLD, Primary, Rank  string
	InHouse, Secondary, Total int
	Record                    string
}
type DomainResult struct {
	Domain string
	Jobs   []Job
	SOA    *SOA
}
type AddressResult struct {
	Host, IPv4, IPv6, IPv6ID, IPv6Type string
	IPv6Valid                          bool
}
type Geo struct {
	ASN, City, Region, Country string
	Longitude, Latitude        *float64
}
type Ping struct {
	Count                 int
	Min, Avg, Max, Jitter *float64
}
type Trace struct {
	Hops *int
	MTU  *int
	Path string
}
type Measurement struct {
	IP, Reverse                       string
	Ping                              Ping
	Trace                             Trace
	Port25, Port80, Port443, StartTLS bool
	Geo                               Geo
}
type Measurer interface {
	Measure(context.Context, string) (Measurement, error)
}

func number(v float64) *float64 { return &v }
func integer(v int) *int        { return &v }
func text(v string) string {
	if v == "" {
		return NA
	}
	return v
}
func boolean(v bool) string {
	if v {
		return "True"
	}
	return "False"
}
