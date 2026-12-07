// Package zfsparse turns the scriptable (-H -p) output of the zpool, zfs and
// zdb commands, and the kstat files under /proc/spl/kstat, into Go values.
//
// Every parser is a pure function of its input so it can be tested against
// output captured from real systems.
package zfsparse

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"

	"github.com/pkg/errors"
)

// Property is one property as reported by `zfs get -Hp` or `zpool get -Hp`.
type Property struct {
	Value  string `json:"value"`
	Source string `json:"source"`
}

// IsLocal reports whether the property was set on the object itself (locally or by zfs receive),
// rather than inherited or defaulted.
func (p Property) IsLocal() bool {
	return p.Source == "local" || p.Source == "received"
}

// IsInherited reports whether the property's value comes from an ancestor dataset.
func (p Property) IsInherited() bool {
	return strings.HasPrefix(p.Source, "inherited from ")
}

// PropertyTable maps object name -> property name -> property.
type PropertyTable map[string]map[string]Property

// ParseProperties parses `zfs get -Hp -o name,property,value,source` or `zpool get -Hp` output
// (both are four tab-separated columns: name, property, value, source).
func ParseProperties(out []byte) (PropertyTable, error) {
	table := PropertyTable{}
	scanner := bufio.NewScanner(bytes.NewReader(out))
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for lineNo := 1; scanner.Scan(); lineNo++ {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 4 {
			return nil, errors.Errorf("property line %d: want 4 tab-separated fields, got %d: %q", lineNo, len(fields), line)
		}
		props, ok := table[fields[0]]
		if !ok {
			props = map[string]Property{}
			table[fields[0]] = props
		}
		props[fields[1]] = Property{Value: fields[2], Source: fields[3]}
	}
	return table, errors.Wrap(scanner.Err(), "reading properties")
}

// ParseKstat parses a named-value kstat file such as /proc/spl/kstat/zfs/arcstats. The first
// line is the kstat header and the second names the columns (name type data). Values that are
// not integers are skipped.
func ParseKstat(out []byte) (map[string]uint64, error) {
	stats := map[string]uint64{}
	lines := strings.Split(string(out), "\n")
	if len(lines) < 2 || !strings.HasPrefix(strings.TrimSpace(lines[1]), "name") {
		return nil, errors.New("not a named kstat file: missing 'name type data' header")
	}
	for _, line := range lines[2:] {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		value, err := strconv.ParseUint(fields[2], 10, 64)
		if err != nil {
			// Signed kstats (type 3) can be negative; keep them as zero rather than failing.
			if signed, serr := strconv.ParseInt(fields[2], 10, 64); serr == nil && signed < 0 {
				stats[fields[0]] = 0
			}
			continue
		}
		stats[fields[0]] = value
	}
	return stats, nil
}

// Txg is one row of /proc/spl/kstat/zfs/<pool>/txgs. Times are nanoseconds.
type Txg struct {
	Txg      uint64 `json:"txg"`
	State    string `json:"state"`
	NDirty   uint64 `json:"ndirty"`
	NWritten uint64 `json:"nwritten"`
	OpenNs   uint64 `json:"otime"`
	QuiesNs  uint64 `json:"qtime"`
	WaitNs   uint64 `json:"wtime"`
	SyncNs   uint64 `json:"stime"`
}

// ParseTxgs parses /proc/spl/kstat/zfs/<pool>/txgs. Only committed ("C") txgs are returned,
// since the times of open ones are not final.
func ParseTxgs(out []byte) ([]Txg, error) {
	lines := strings.Split(string(out), "\n")
	var header []string
	var txgs []Txg
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] == "txg" {
			header = fields
			continue
		}
		if header == nil || len(fields) != len(header) {
			continue
		}
		row := map[string]string{}
		for i, h := range header {
			row[h] = fields[i]
		}
		if row["state"] != "C" {
			continue
		}
		txgs = append(txgs, Txg{
			Txg:      parseUintOrZero(row["txg"]),
			State:    row["state"],
			NDirty:   parseUintOrZero(row["ndirty"]),
			NWritten: parseUintOrZero(row["nwritten"]),
			OpenNs:   parseUintOrZero(row["otime"]),
			QuiesNs:  parseUintOrZero(row["qtime"]),
			WaitNs:   parseUintOrZero(row["wtime"]),
			SyncNs:   parseUintOrZero(row["stime"]),
		})
	}
	if header == nil {
		return nil, errors.New("txgs kstat: no header line")
	}
	return txgs, nil
}

func parseUintOrZero(s string) uint64 {
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// ParseDDTSummary finds the "dedup: DDT entries N, size X on disk, Y in core" line of
// `zpool status -D` and returns the entry count and in-core bytes per entry. ok is false if the
// pool has no DDT.
func ParseDDTSummary(out []byte) (entries uint64, inCoreBytesPerEntry uint64, ok bool) {
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "dedup: DDT entries ") {
			continue
		}
		// dedup: DDT entries 1234, size 456B on disk, 789B in core
		rest := strings.TrimPrefix(line, "dedup: DDT entries ")
		parts := strings.Split(rest, ",")
		if len(parts) < 3 {
			return 0, 0, false
		}
		n, err := strconv.ParseUint(strings.TrimSpace(parts[0]), 10, 64)
		if err != nil {
			return 0, 0, false
		}
		core := strings.Fields(strings.TrimSpace(parts[2]))
		if len(core) == 0 {
			return 0, 0, false
		}
		size, err := ParseHumanBytes(core[0])
		if err != nil {
			return 0, 0, false
		}
		return n, size, true
	}
	return 0, 0, false
}

// ParseHumanBytes parses ZFS's human-readable sizes (512, 1.5K, 320B, 2.00M, ...) into bytes.
func ParseHumanBytes(s string) (uint64, error) {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "B"))
	if s == "" {
		return 0, errors.New("empty size")
	}
	mult := 1.0
	switch s[len(s)-1] {
	case 'K':
		mult = 1 << 10
	case 'M':
		mult = 1 << 20
	case 'G':
		mult = 1 << 30
	case 'T':
		mult = 1 << 40
	case 'P':
		mult = 1 << 50
	}
	if mult != 1 {
		s = s[:len(s)-1]
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, errors.Wrapf(err, "size %q", s)
	}
	return uint64(v * mult), nil
}

// ZdbVdev is one top-level vdev from `zdb -C`.
type ZdbVdev struct {
	ID     int    `json:"id"`
	Type   string `json:"type"`
	Ashift int    `json:"ashift"`
	IsLog  bool   `json:"is_log"`
	// Paths are the device paths of the vdev's leaves.
	Paths []string `json:"paths,omitempty"`
}

// ParseZdbConfig extracts the ashift of each top-level vdev from `zdb -C <pool>`. The output is
// an indented nvlist dump; top-level vdevs are the children[N] of vdev_tree, and ashift and
// is_log are reported only at that level.
func ParseZdbConfig(out []byte) []ZdbVdev {
	var vdevs []ZdbVdev
	topIndent := -1
	var cur *ZdbVdev
	for _, raw := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimLeft(raw, " ")
		indent := len(raw) - len(trimmed)
		if strings.HasPrefix(trimmed, "children[") {
			if topIndent == -1 || indent == topIndent {
				topIndent = indent
				idx := strings.TrimSuffix(strings.TrimPrefix(trimmed, "children["), "]:")
				id, _ := strconv.Atoi(idx)
				vdevs = append(vdevs, ZdbVdev{ID: id})
				cur = &vdevs[len(vdevs)-1]
			}
			continue
		}
		if cur == nil || indent < topIndent+4 {
			continue
		}
		key, value, found := strings.Cut(trimmed, ": ")
		if !found {
			continue
		}
		value = strings.Trim(value, "'")
		if key == "path" {
			cur.Paths = append(cur.Paths, value)
			continue
		}
		if indent != topIndent+4 {
			continue
		}
		switch key {
		case "type":
			cur.Type = value
		case "ashift":
			cur.Ashift, _ = strconv.Atoi(value)
		case "is_log":
			cur.IsLog = value == "1"
		}
	}
	return vdevs
}
