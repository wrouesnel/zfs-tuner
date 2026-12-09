# zfs-tuner

Inspect a badly performing ZFS pool, find where its I/O time goes, match its configuration
and behaviour against documented OpenZFS best practice, and tune it: applying the fixes that
are established practice, and testing experimental I/O tunings against the live workload,
keeping only those that measurably help. Every change is journaled and can be rolled back.

Linux (OpenZFS 2.1 and later). Run it as root: reading vdev ashifts (`zdb`) and every change
need it.

## Building

```sh
go run mage.go binary
./zfs-tuner --help
```

The binary is static (no CGO) and only needs the `zpool`, `zfs` and `zdb` commands of the host.

## Usage

```sh
zfs-tuner report                         # sample for 30s, then report (the default command)
zfs-tuner report --duration 5m           # sample longer, while the slow workload runs
zfs-tuner collect --duration 10m -o slow.json   # record to a file...
zfs-tuner report -i slow.json            # ...and analyse it here or on another machine
zfs-tuner tune                           # show the fixes that would be applied (dry run)
zfs-tuner tune --apply --persist         # apply the safe fixes, and persist them across reboots
zfs-tuner tune --apply --rule 'dataset.*'  # also apply the review-risk fixes of these rules
zfs-tuner experiment                     # list the I/O tuning trials proposed for this workload
zfs-tuner experiment --trial queue.async_write.tank   # writes zfs-tuner-experiment-<host>-<time>.json
zfs-tuner apply zfs-tuner-experiment-*.json --persist   # apply the changes that won, any time later
zfs-tuner history                        # journals of every change made
zfs-tuner rollback                       # undo the most recent change set (--all: every one)
zfs-tuner rules                          # every rule, and the documentation it follows
```

### What it collects

`report`, `collect`, `tune` and `experiment` start with a **snapshot** of the configuration,
then **sample counters over a window** (`--duration`, `--interval`), so the analysis sees the
system under its real load rather than since-boot averages:

| Snapshot | Time series (min / mean / p50 / p95 / max of each) |
|---|---|
| pool properties, `zpool status` vdev tree, error counters, scrub/resilver | per-vdev ops, bandwidth and average I/O size (`zpool iostat -lq`) |
| dataset properties (inheritance-aware) | per-vdev latency split into time **on the device** and **queued inside ZFS**, by I/O class (sync/async read/write) |
| per-vdev ashift (`zdb -C`), dedup table size, snapshot count, vdev fill | per-vdev ZFS queue depths (active and pending per class) |
| every ZFS module parameter | txg sync times and dirty data per txg |
| block devices: rotational, scheduler, sector sizes, `max_sectors_kb`, `nr_requests`, NCQ depth, write cache, zoned (SMR) | ARC demand hit ratio, size, target, memory throttling, L2ARC hit ratio |
| sysctls (`vm.swappiness`, `vm.min_free_kbytes`, `vm.zone_reclaim_mode`, ...) | write throttle delays (`dmu_tx`), ZIL commit rate and bytes to SLOG/main pool |
| kernel command line (`init_on_alloc`), cpufreq governors, THP | CPU iowait/system, swap in/out, allocation stalls, I/O and memory pressure (PSI) |

A recording is JSON (`collect -o`), so it can be analysed elsewhere or kept as a before/after
record.

### Isolating the bottleneck

`perf.bottleneck` reports, per pool, where I/O time goes and why:

- **ZFS queue** – an I/O class sits at its `zfs_vdev_<class>_max_active` limit with I/Os
  pending, and they wait longer in ZFS's queue than on the device. The device may have
  headroom for more concurrent I/O.
- **Devices** – time on the device dominates and is slow for its media (rotating disk or
  SSD). `perf.slow-device` then picks out a device much slower than its peers.
- **Write throttle** – writers are delayed because dirty data reached its limit, or
  transaction groups take seconds to sync.
- **Small I/O** – writes reach the devices as small I/Os that aggregation isn't merging.

Async writes always wait in ZFS's queue for their transaction group; that is by design and
invisible to applications, so it only counts as a bottleneck when the write throttle shows
the pool can't keep up.

### Fixes: safe, review and manual

Each finding cites the OpenZFS (or kernel) documentation it follows and lists its fixes:

- **safe** – only improves performance; doesn't weaken data safety or change application
  semantics (e.g. `compression=lz4`, `relatime=on`, `xattr=sa`, `dedup=off` where it saves
  nothing, a `bfq` scheduler replaced). `tune --apply` applies these.
- **review** – trades something off or depends on the workload (`sync=standard` where it was
  `disabled`, `dnodesize=auto`, `autotrim`, ARC size, `vm.swappiness`). Applied only when named
  with `--rule`.
- **manual** – needs you: recreate a vdev with the right ashift, replace a slow disk, add a
  SLOG, change the kernel command line.

ZFS property fixes are made on the fewest datasets that cover every affected one: where a bad
value is inherited, its source is fixed. Datasets on a pool GRUB boots from are left alone
where GRUB couldn't read the result.

### Experiments

Changes whose benefit depends on the workload – I/O scheduler limits, dirty data sizing,
aggregation, block queue settings – are proposed as **trials**, each with a hypothesis, the
change, an **objective** metric and **guardrails**. `zfs-tuner experiment --trial <id>`:

1. measures a baseline window with the system as it is,
2. applies the change (journaled), waits for it to settle, measures a trial window,
3. rolls the change back, and repeats for `--rounds` (default 3), so a drifting workload
   isn't mistaken for the change's effect,
4. judges the change a win only if the objective improved by `--min-improvement` (default
   5%) on average and in most rounds, and no guardrail got worse by more than 10%.

Every run writes a **results file** (`-o`, default `zfs-tuner-experiment-<host>-<time>.json`),
saved after each trial so an interrupted run keeps the trials that finished. It holds each
trial's rounds and verdict, and the value every setting had before the experiment.
`zfs-tuner apply <file>` applies the winning changes later, journaled like any other change
(`--persist` to make them permanent, `--trial` to pick some, `--dry-run` to look first). It
checks each setting against the system as it is now: one that already has the new value is
left alone, and one that something else has changed since the experiment stops the apply,
since the measured result may no longer hold, unless you pass `--force`. So does a results
file from another host. Trials are tested one at a time, so if several won, applying them
together is untested: `apply` says so, and refuses two winners that set the same setting
differently. `--keep` instead applies a winning change as soon as its trial ends.

The system is restored whatever happens: an error, a losing trial, or Ctrl-C. By default the
live workload is measured; `--workload 'fio job.fio'` runs a command during every window
instead. A trial of your own:

```sh
zfs-tuner experiment \
  --change module:zfs_vdev_async_write_max_active=20 \
  --objective 'vdev.total_read_wait_ms{pool=tank,vdev=tank}:mean:lower' \
  --guardrail 'vdev.write_bytes_per_s{pool=tank,vdev=tank}:mean:higher'
```

Changes are `module:<param>=<v>`, `sysctl:<key>=<v>`, `block:<disk>/<attr>=<v>`,
`zfs:<dataset>/<prop>=<v>` and `zpool:<pool>/<prop>=<v>`. Metric names are those in the
report's metrics table.

### Journals and rollback

Before any change is made, its journal records the change and the value it replaces, and it's
saved again after each step, so an interrupted run leaves an exact record. `rollback` restores
the previous values newest-first (`zfs inherit` where a property wasn't set locally) and the
previous contents of the persistence files. Journals live in `/var/lib/zfs-tuner`
(`--journal-dir`, or `journal_dir` in the config).

`--persist` writes runtime settings to files zfs-tuner owns:

| Setting | File |
|---|---|
| ZFS module parameters | `/etc/modprobe.d/zfs-tuner.conf` (rebuild the initramfs if root is on ZFS) |
| sysctls | `/etc/sysctl.d/90-zfs-tuner.conf` |
| block queue settings | `/etc/udev/rules.d/90-zfs-tuner.rules`, matching disks by `/dev/disk/by-id` |

## Using it as a library

Everything the command does is available to Go programs. `pkg/zfstuner` ties it together
(the command is built on it); the packages it uses carry the knowledge itself and can be used
directly.

```go
import (
	"github.com/wrouesnel/zfs-tuner/pkg/rules"
	"github.com/wrouesnel/zfs-tuner/pkg/zfstuner"
)

host := zfstuner.Local()
rec, err := host.Record(ctx, zfstuner.RecordOptions{Duration: time.Minute})
analysis := zfstuner.Analyze(rec, rules.Options{})   // findings, metrics, proposed trials
plan := analysis.Plan(zfstuner.PlanOptions{})        // the safe fixes
journal, err := host.Apply(ctx, "tune", plan.Apply, false)
err = host.Tuner().Rollback(ctx, journal)
```

| Package | What it offers |
|---|---|
| `zfstuner` | `Host` (a machine: record, apply, check, experiment), `Analyze`, `Plan`, `Check`. |
| `rules` | The best practice rules (`rules.All()`: ID, summary, references), `Analyze`, and the `Finding`, `Action` and `Trial` types they produce. |
| `collect` | Configuration snapshots and recordings of metrics over time, and their JSON files. |
| `metrics` | Rates, latencies and summaries derived from a recording, by metric name. |
| `tuner` | Applying `Action`s, persisting them, journals and rollback. |
| `experiment` | A/B testing a `Trial` against the workload; results files and their winning changes. |
| `zfsparse` | Parsers for `zpool`, `zfs` and `zdb` output and ZFS kstats. |

A `Host` reaches its machine only through an `afero.Fs` (for `/proc`, `/sys` and `/etc`) and
a `system.Runner` (for `zpool`, `zfs` and `zdb`), so it can describe another machine too: give
it a Runner that runs commands there (over SSH, say), an Fs that reads its files (afero's
`sftpfs`) and a `ResolveDevice`. `system.FakeRunner` and an in-memory Fs make tests easy; see
the package tests. The API is pre-1.0 and may still change.

## Testing

`go run mage.go test` runs the unit tests: parsers against captured output, rules against
synthetic snapshots and recordings, the tuner and experiments against a fake system.

`test/vm/run.sh` is the end-to-end test. It never touches the host's pools: it boots an Ubuntu
24.04 cloud image under QEMU/KVM (cached in `~/.cache/zfs-tuner-vm`) with three virtio-scsi
disks presented as rotating 4K-sector drives, one throttled to be a slow disk. Inside, it builds
a deliberately misconfigured RAID-Z pool under an fio workload and checks that `report` finds
each problem, `tune --apply --persist` fixes the safe ones (and review ones only when named),
`rollback` restores every value and file, and experiments run, decide and always leave the
system as it was, including when interrupted. `KEEP_VM=1` leaves the VM running to explore.
It takes about 15 minutes, most of it installing ZFS.

## Configuration

Optional. zfs-tuner reads `./zfs-tuner.yml`, then `/etc/zfs-tuner/zfs-tuner.yml`, or the file
named by `--config-file`. [`zfs-tuner.yml`](zfs-tuner.yml) lists every key with its default:
rule thresholds, rules and datasets to exclude, and experiment defaults.

## Layout

| Path | Purpose |
|---|---|
| `cmd/zfs-tuner` | `main`: calls the entrypoint. |
| `pkg/entrypoints/zfs_tuner` | Command line, configuration and the commands. |
| `pkg/zfsparse` | Parsers for `zpool`/`zfs`/`zdb` scriptable output and kstats. |
| `pkg/collect` | Snapshot and time-series collection; the JSON recording format. |
| `pkg/metrics` | Rates, ratios and latencies derived from samples, and their summaries. |
| `pkg/rules` | Best practice rules: findings, evidence, references, fixes and trials. |
| `pkg/tuner` | Applying changes, journals, persistence and rollback. |
| `pkg/experiment` | A/B trials of tunings against the workload. |
| `pkg/zfstuner` | The library interface: the command is built on it. |
| `pkg/report` | Text and JSON rendering. |
| `pkg/system` | Running commands (and a fake for tests). |
| `test/vm` | End-to-end tests in a throwaway VM. |

Build targets come from [golang-template](https://github.com/wrouesnel/golang-template)'s
`magebuild`: `go run mage.go -l` lists them; CI runs `style`, `lint`, `test` and `binary`.
