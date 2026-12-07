package rules

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/wrouesnel/zfs-tuner/pkg/collect"
	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

func datasetRules() []Rule {
	return []Rule{
		{
			ID: "dataset.atime", Category: "dataset",
			Summary:    "Set relatime=on or atime=off to minimise I/O for access time updates.",
			References: []string{docWorkload + "atime-updates", docProps + "atime"},
			Check: propertyRule("atime", "relatime", "on", Warning, Safe,
				func(p map[string]zfsparse.Property) bool {
					return p["atime"].Value == "on" && p["relatime"].Value == "off"
				},
				"Access times are written on every read",
				"With atime=on and relatime=off every read becomes a write. relatime=on updates access times at most once a day (and when the file changes), which keeps tools that rely on atime working."),
		},
		{
			ID: "dataset.compression", Category: "dataset",
			Summary:    "Enable compression (LZ4 if unsure): it is usually faster than not compressing, as it means less I/O.",
			References: []string{docWorkload + "lz4-compression", docWorkload + "compression", docProps + "compression"},
			Check: propertyRule("compression", "compression", "lz4", Warning, Safe,
				func(p map[string]zfsparse.Property) bool { return p["compression"].Value == "off" },
				"Compression is off",
				"LZ4 compresses fast enough that the reduced I/O outweighs its CPU cost, and it gives up early on incompressible data. Only data written after the change is compressed."),
		},
		{
			ID: "dataset.xattr", Category: "dataset",
			Summary:    "On Linux, store extended attributes in the dnode (xattr=sa) rather than in hidden directories.",
			References: []string{docProps + "xattr"},
			Check: propertyRule("xattr", "xattr", "sa", Warning, Safe,
				func(p map[string]zfsparse.Property) bool {
					return p["type"].Value == "filesystem" && (p["xattr"].Value == "on" || p["xattr"].Value == "dir")
				},
				"Extended attributes are stored as directories",
				"With xattr=dir every extended attribute (SELinux labels, POSIX ACLs, Samba metadata) is a separate hidden file needing extra seeks. xattr=sa stores them in the file's dnode. Existing attributes stay readable."),
		},
		{
			ID: "dataset.dnodesize", Category: "dataset",
			Summary:    "With xattr=sa, use dnodesize=auto so attributes fit in the dnode instead of spilling to an extra block.",
			References: []string{docProps + "dnodesize"},
			Check:      checkDnodesize,
		},
		{
			ID: "dataset.sync", Category: "dataset",
			Summary:    "Leave sync=standard unless a workload needs otherwise: sync=always slows every write, sync=disabled risks losing acknowledged writes.",
			References: []string{docProps + "sync", docWorkload + "synchronous-i-o"},
			Check:      checkSync,
		},
		{
			ID: "dataset.primarycache", Category: "dataset",
			Summary:    "Cache both data and metadata in the ARC (primarycache=all) unless the application caches data itself.",
			References: []string{docProps + "primarycache", docWorkload + "adaptive-replacement-cache"},
			Check: propertyRule("primarycache", "primarycache", "all", Info, Review,
				func(p map[string]zfsparse.Property) bool {
					v := p["primarycache"].Value
					return v == "none" || v == "metadata"
				},
				"File data is not cached in the ARC",
				"primarycache=metadata or none means every data read goes to disk. That's right for a database with its own buffer cache (e.g. PostgreSQL shared_buffers sized large); otherwise it is a common cause of slow reads."),
		},
		{
			ID: "dataset.checksum", Category: "dataset",
			Summary:    "Never turn checksums off: it disables self-healing and saves almost no CPU.",
			References: []string{docProps + "checksum"},
			Check: propertyRule("checksum", "checksum", "on", Warning, Safe,
				func(p map[string]zfsparse.Property) bool { return p["checksum"].Value == "off" },
				"Checksums are disabled",
				"Without checksums ZFS can't detect or repair corruption. The CPU saved is negligible (fletcher4 is vectorised)."),
		},
		{
			ID: "dataset.zvol-volblocksize", Category: "dataset",
			Summary:    "zvols on RAID-Z use a volblocksize large enough to avoid parity and padding overhead.",
			References: []string{docWorkload + "zvol-volblocksize", docWorkload + "raid-z-stripe-width", docProps + "volblocksize"},
			Check:      checkZvolBlocksize,
		},
		{
			ID: "dataset.recordsize-workload", Category: "dataset",
			Summary:    "Datasets holding databases or VM images use a recordsize matching their I/O size.",
			References: []string{docWorkload + "dataset-recordsize", docWorkload + "database-workloads", docWorkload + "virtual-machines"},
			Check:      checkRecordsizeWorkload,
		},
	}
}

// propertyRule builds a rule that finds datasets where bad holds and proposes setting fixProp
// to fixValue on the datasets that cover them.
func propertyRule(prop, fixProp, fixValue string, sev Severity, risk Risk,
	bad func(map[string]zfsparse.Property) bool, title, recommendation string,
) func(c *Context) []Finding {
	return func(c *Context) []Finding {
		var out []Finding
		for _, p := range c.Snap.Pools {
			roots := c.coveringDatasets(p, prop, bad)
			if len(roots) == 0 {
				continue
			}
			f := Finding{
				Severity: sev, Subject: p.Name, Title: title,
				Recommendation: recommendation,
			}
			for _, r := range roots {
				props := p.Datasets[r]
				f.Evidence = append(f.Evidence, fmt.Sprintf("%s: %s=%s (%s)", r, prop, props[prop].Value, props[prop].Source))
				f.Actions = append(f.Actions, zfsSet(r, fixProp, fixValue, props[fixProp], risk))
			}
			f.Evidence = append(f.Evidence, fmt.Sprintf("%d dataset(s) affected including descendants", countAffected(p, roots)))
			out = append(out, f)
		}
		return out
	}
}

// isBootPool reports whether a pool looks like a GRUB boot pool, whose features GRUB must read.
func isBootPool(p *collect.Pool) bool {
	if compat := p.Props["compatibility"].Value; strings.Contains(compat, "grub") {
		return true
	}
	for _, props := range p.Datasets {
		if mp := props["mountpoint"].Value; mp == "/boot" {
			return true
		}
	}
	return false
}

func checkDnodesize(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		if isBootPool(p) {
			continue // GRUB can't read large dnodes
		}
		if p.Props["feature@large_dnode"].Value == "disabled" {
			continue
		}
		bad := func(props map[string]zfsparse.Property) bool {
			return props["type"].Value == "filesystem" && props["xattr"].Value == "sa" && props["dnodesize"].Value == "legacy"
		}
		roots := c.coveringDatasets(p, "dnodesize", bad)
		if len(roots) == 0 {
			continue
		}
		f := Finding{
			Severity: Info, Subject: p.Name, Title: "xattr=sa with dnodesize=legacy",
			Recommendation: "Legacy 512-byte dnodes leave little room for system attributes, so files with ACLs or " +
				"SELinux labels need an extra spill block. dnodesize=auto avoids that for new files. " +
				"Don't use it on a pool a bootloader must read (GRUB doesn't support large dnodes).",
		}
		for _, r := range roots {
			f.Evidence = append(f.Evidence, fmt.Sprintf("%s: xattr=sa, dnodesize=legacy (%s)", r, p.Datasets[r]["dnodesize"].Source))
			f.Actions = append(f.Actions, zfsSet(r, "dnodesize", "auto", p.Datasets[r]["dnodesize"], Review))
		}
		out = append(out, f)
	}
	return out
}

func checkSync(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		for _, mode := range []string{"always", "disabled"} {
			roots := c.coveringDatasets(p, "sync", func(props map[string]zfsparse.Property) bool { return props["sync"].Value == mode })
			if len(roots) == 0 {
				continue
			}
			f := Finding{Severity: Warning, Subject: p.Name}
			if mode == "always" {
				f.Title = "sync=always forces every write through the ZIL"
				f.Recommendation = "Every write waits for stable storage, which is far slower than buffering. Keep it only where an " +
					"application needs it but can't request it (some NFS or iSCSI setups); otherwise use sync=standard, " +
					"which still honours fsync and O_SYNC."
			} else {
				f.Title = "sync=disabled acknowledges writes before they are safe"
				f.Recommendation = "This is fast but a crash or power loss loses up to several seconds of writes that applications " +
					"were told were durable. If it was set to work around slow sync writes, use sync=standard with a SLOG instead."
			}
			for _, r := range roots {
				f.Evidence = append(f.Evidence, fmt.Sprintf("%s: sync=%s (%s)", r, mode, p.Datasets[r]["sync"].Source))
				f.Actions = append(f.Actions, zfsSet(r, "sync", "standard", p.Datasets[r]["sync"], Review))
			}
			out = append(out, f)
		}
	}
	return out
}

func raidzParity(p *collect.Pool) int {
	worst := 0
	for _, v := range p.Status.TopLevel {
		if v.Class != zfsparse.ClassNormal {
			continue
		}
		switch v.Type() {
		case "raidz1":
			worst = max(worst, 1)
		case "raidz2":
			worst = max(worst, 2)
		case "raidz3":
			worst = max(worst, 3)
		}
	}
	return worst
}

func checkZvolBlocksize(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		parity := raidzParity(p)
		if parity == 0 {
			continue
		}
		for name, props := range p.Datasets {
			if props["type"].Value != "volume" || c.datasetExcluded(name) {
				continue
			}
			vbs, err := strconv.Atoi(props["volblocksize"].Value)
			if err != nil || vbs >= 16384 {
				continue
			}
			out = append(out, Finding{
				Severity: Warning, Subject: name, Title: fmt.Sprintf("zvol on RAID-Z%d has volblocksize %dK", parity, vbs/1024),
				Evidence: []string{fmt.Sprintf("volblocksize=%d on a raidz%d pool", vbs, parity)},
				Recommendation: "Small blocks on RAID-Z carry a full set of parity sectors plus padding each, so the zvol uses far more " +
					"space and I/O than its size suggests. volblocksize can't be changed: create a new zvol with 16K or larger " +
					"(or use mirrors for block-storage workloads) and copy the data across.",
				Actions: []Action{manual(fmt.Sprintf("zfs create -V <size> -o volblocksize=16K %s-new && copy the data across", name))},
			})
		}
	}
	return out
}

// workloadHints maps substrings of dataset names or mountpoints to the workload they suggest and
// the recordsize documented for it.
var workloadHints = []struct { //nolint:gochecknoglobals
	match      []string
	workload   string
	recordsize int
	section    string
}{
	{[]string{"mysql", "mariadb", "innodb"}, "MySQL/InnoDB data", 16384, "innodb"},
	{[]string{"postgres", "pgsql", "pgdata"}, "PostgreSQL data", 0, "postgresql"},
	{[]string{"libvirt", "images", "vm", "qemu", "kvm"}, "VM disk images", 0, "qemu-kvm-xen"},
}

func checkRecordsizeWorkload(c *Context) []Finding {
	var out []Finding
	for _, p := range c.Snap.Pools {
		for name, props := range p.Datasets {
			if props["type"].Value != "filesystem" || c.datasetExcluded(name) || props["recordsize"].IsLocal() {
				continue // a locally set recordsize was chosen on purpose
			}
			rs, _ := strconv.Atoi(props["recordsize"].Value)
			hay := strings.ToLower(name + " " + props["mountpoint"].Value)
			for _, h := range workloadHints {
				if !containsWord(hay, h.match) {
					continue
				}
				if h.recordsize != 0 && rs == h.recordsize {
					continue
				}
				f := Finding{
					Severity: Info, Subject: name,
					Title:    fmt.Sprintf("Looks like %s, with the default recordsize %dK", h.workload, rs/1024),
					Evidence: []string{fmt.Sprintf("name/mountpoint %q; recordsize=%d (%s)", name+" "+props["mountpoint"].Value, rs, props["recordsize"].Source)},
					Recommendation: "Software that reads and writes fixed-size records performs best with a matching recordsize; a larger " +
						"recordsize turns each small update into a read-modify-write of the whole record. See the documentation's " +
						"section for this workload. Only files written after the change use the new recordsize.",
					References: []string{docWorkload + h.section, docWorkload + "dataset-recordsize"},
				}
				if h.recordsize != 0 {
					f.Actions = []Action{zfsSet(name, "recordsize", strconv.Itoa(h.recordsize), props["recordsize"], Review)}
				} else {
					f.Actions = []Action{manual(fmt.Sprintf("zfs set recordsize=<record size of the workload> %s (see %s)", name, docWorkload+h.section))}
				}
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// containsWord reports whether any word appears in s as a whole path or word component.
func containsWord(s string, words []string) bool {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == '/' || r == ' ' || r == '-' || r == '_' || r == '.'
	})
	for _, f := range fields {
		for _, w := range words {
			if f == w {
				return true
			}
		}
	}
	return false
}
