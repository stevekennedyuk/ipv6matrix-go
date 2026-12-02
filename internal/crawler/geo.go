package crawler

import (
	"bufio"
	"encoding/csv"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"

	"github.com/oschwald/geoip2-golang"
)

type PrefixDB struct {
	entries []prefixEntry
	ranges  []prefixRange
}
type prefixEntry struct {
	prefix netip.Prefix
	id     string
}
type prefixRange struct{ start, end, kind string }

func LoadPrefixes(path string) (*PrefixDB, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	db := &PrefixDB{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "%%") {
			parts := strings.SplitN(line, ":", 2)
			bounds := strings.SplitN(strings.TrimPrefix(parts[0], "%%"), "-", 2)
			if len(parts) != 2 || len(bounds) != 2 {
				return nil, fmt.Errorf("invalid IPv6 type range: %s", line)
			}
			db.ranges = append(db.ranges, prefixRange{strings.TrimSpace(bounds[0]), strings.TrimSpace(bounds[1]), strings.TrimSpace(parts[1])})
			continue
		}
		fields, e := csv.NewReader(strings.NewReader(line)).Read()
		if e != nil || len(fields) != 5 {
			return nil, fmt.Errorf("invalid IPv6 prefix row: %s", line)
		}
		prefix, e := netip.ParsePrefix(strings.TrimSpace(fields[4]))
		if e != nil || !prefix.Addr().Is6() {
			return nil, fmt.Errorf("invalid IPv6 prefix %q", fields[4])
		}
		db.entries = append(db.entries, prefixEntry{prefix.Masked(), strings.TrimSpace(fields[0])})
	}
	slices.SortStableFunc(db.entries, func(a, b prefixEntry) int { return b.prefix.Bits() - a.prefix.Bits() })
	return db, scanner.Err()
}
func (db *PrefixDB) Classify(ip netip.Addr) (string, string) {
	for _, entry := range db.entries {
		if entry.prefix.Contains(ip) {
			kind := "undefined"
			for _, r := range db.ranges {
				if entry.id >= r.start && entry.id < r.end {
					kind = r.kind
					break
				}
			}
			return entry.id, kind
		}
	}
	return NA, "undefined"
}

type GeoReader struct{ city, asn *geoip2.Reader }

func OpenGeo(c Config) (*GeoReader, error) {
	if !c.Has("geoip") {
		return nil, nil
	}
	city, err := geoip2.Open(c.CityDB)
	if err != nil {
		return nil, err
	}
	asn, err := geoip2.Open(c.ASNDB)
	if err != nil {
		city.Close()
		return nil, err
	}
	return &GeoReader{city, asn}, nil
}
func (g *GeoReader) Close() error {
	if g == nil {
		return nil
	}
	return errors.Join(g.city.Close(), g.asn.Close())
}
func (g *GeoReader) Lookup(address string) (Geo, error) {
	var result Geo
	if g == nil {
		return result, nil
	}
	ip := net.ParseIP(address)
	if ip == nil {
		return result, fmt.Errorf("invalid address %q", address)
	}
	if ip.To4() == nil {
		return result, nil
	} // Preserve the original IPv4-based geography.
	city, err := g.city.City(ip)
	if err != nil {
		return result, err
	}
	asn, err := g.asn.ASN(ip)
	if err != nil {
		return result, err
	}
	result.Country = city.Country.IsoCode
	result.City = city.City.Names["en"]
	if len(city.Subdivisions) > 0 {
		result.Region = city.Subdivisions[len(city.Subdivisions)-1].Names["en"]
	}
	if city.Country.IsoCode != "" || city.City.GeoNameID != 0 {
		result.Longitude = number(city.Location.Longitude)
		result.Latitude = number(city.Location.Latitude)
	}
	if asn.AutonomousSystemNumber != 0 {
		result.ASN = fmt.Sprintf("AS%d %s", asn.AutonomousSystemNumber, asn.AutonomousSystemOrganization)
	}
	return result, nil
}
