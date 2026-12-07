package collect

import (
	"bufio"
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"
	logutil "github.com/wrouesnel/go.logutil"
	"go.uber.org/zap"

	"github.com/wrouesnel/zfs-tuner/pkg/zfsparse"
)

// VMStatKeys are the /proc/vmstat counters sampled.
//
//nolint:gochecknoglobals
var VMStatKeys = []string{"pswpin", "pswpout", "allocstall_normal", "allocstall_movable", "compact_stall", "pgmajfault"}

// RecordOptions controls a recording.
type RecordOptions struct {
	Duration time.Duration
	Interval time.Duration
	// OnSample, if set, is called after each sample is taken.
	OnSample func(n int, s *Sample)
}

// Record takes samples every opts.Interval for opts.Duration, after the snapshot was taken. It
// stops early, keeping what it has, if ctx is cancelled.
func (c *Collector) Record(ctx context.Context, snap *Snapshot, version string, opts RecordOptions) (*Recording, error) {
	l := logutil.FromCtx(ctx)
	if opts.Interval < time.Second {
		return nil, errors.New("sample interval must be at least 1s")
	}
	rec := &Recording{Format: RecordingFormat, Version: version, Snapshot: snap, Interval: opts.Interval}

	streamCtx, stopStreams := context.WithCancel(ctx)
	defer stopStreams()
	iostats := newIostatStreams()
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stopStreams()
	for _, pool := range snap.AllPoolNames() {
		if err := c.startIostat(streamCtx, &wg, pool, opts.Interval, iostats); err != nil {
			l.Warn("Per-vdev latency won't be recorded", zap.String("pool", pool), zap.Error(err))
		}
	}

	lastTxg := map[string]uint64{}
	take := func() {
		s := c.sample(ctx, snap.AllPoolNames(), lastTxg, iostats)
		rec.Samples = append(rec.Samples, *s)
		if opts.OnSample != nil {
			opts.OnSample(len(rec.Samples), s)
		}
	}
	take()
	ticker := time.NewTicker(opts.Interval)
	defer ticker.Stop()
	deadline := time.NewTimer(opts.Duration)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			l.Info("Recording interrupted: keeping the samples taken", zap.Int("samples", len(rec.Samples)))
			return rec, nil
		case <-deadline.C:
			// End on a sample, unless the ticker has only just taken one.
			if last := rec.Samples[len(rec.Samples)-1].Time; c.now().Sub(last) >= opts.Interval/2 {
				take()
			}
			return rec, nil
		case <-ticker.C:
			take()
		}
	}
}

type iostatStreams struct {
	mu     sync.Mutex
	latest map[string][]zfsparse.IostatLatency
}

func newIostatStreams() *iostatStreams {
	return &iostatStreams{latest: map[string][]zfsparse.IostatLatency{}}
}

// take returns the newest report for pool and forgets it, so an interval with no new report
// is recorded as missing rather than as a repeat.
func (s *iostatStreams) take(pool string) []zfsparse.IostatLatency {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.latest[pool]
	delete(s.latest, pool)
	return r
}

// startIostat runs `zpool iostat -vHplqP -y pool interval`, which prints one report per interval
// with the average latency over it and the queue depths at its end. With -H the reports aren't separated, so the number of
// lines in a report is found from a one-shot run first.
func (c *Collector) startIostat(ctx context.Context, wg *sync.WaitGroup, pool string, interval time.Duration, into *iostatStreams) error {
	once, err := c.Runner.Run(ctx, "zpool", "iostat", "-vHplqP", pool)
	if err != nil {
		return err
	}
	lines := 0
	for _, line := range strings.Split(string(once), "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	secs := strconv.Itoa(int(interval.Round(time.Second) / time.Second))
	stream, err := c.Runner.Stream(ctx, "zpool", "iostat", "-vHplqP", "-y", pool, secs)
	if err != nil {
		return err
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer stream.Close()
		go func() {
			<-ctx.Done()
			_ = stream.Close()
		}()
		scanner := bufio.NewScanner(stream)
		var buf []string
		for scanner.Scan() {
			if strings.TrimSpace(scanner.Text()) == "" {
				continue
			}
			buf = append(buf, scanner.Text())
			if len(buf) < lines {
				continue
			}
			report, err := zfsparse.ParseIostatLatency([]byte(strings.Join(buf, "\n")), pool)
			buf = nil
			if err != nil {
				continue
			}
			into.mu.Lock()
			into.latest[pool] = report
			into.mu.Unlock()
		}
	}()
	return nil
}

func (c *Collector) sample(ctx context.Context, pools []string, lastTxg map[string]uint64, iostats *iostatStreams) *Sample {
	l := logutil.FromCtx(ctx)
	s := &Sample{Time: c.now(), Pools: map[string]*PoolSample{}, PSI: map[string]float64{}, VMStat: map[string]uint64{}}
	var err error
	if s.ARC, err = c.kstat("/proc/spl/kstat/zfs/arcstats"); err != nil {
		l.Debug("arcstats unreadable", zap.Error(err))
	}
	if s.DmuTx, err = c.kstat("/proc/spl/kstat/zfs/dmu_tx"); err != nil {
		l.Debug("dmu_tx unreadable", zap.Error(err))
	}
	if s.ZIL, err = c.kstat("/proc/spl/kstat/zfs/zil"); err != nil {
		l.Debug("zil kstat unreadable", zap.Error(err))
	}
	if stat, err := c.path("/proc/stat").ReadFile(); err == nil {
		for _, line := range strings.Split(string(stat), "\n") {
			f := strings.Fields(line)
			if len(f) > 1 && f[0] == "cpu" {
				for _, v := range f[1:] {
					n, _ := strconv.ParseUint(v, 10, 64)
					s.CPU = append(s.CPU, n)
				}
				break
			}
		}
	}
	if vm, err := c.path("/proc/vmstat").ReadFile(); err == nil {
		want := map[string]bool{}
		for _, k := range VMStatKeys {
			want[k] = true
		}
		for _, line := range strings.Split(string(vm), "\n") {
			f := strings.Fields(line)
			if len(f) == 2 && want[f[0]] {
				s.VMStat[f[0]], _ = strconv.ParseUint(f[1], 10, 64)
			}
		}
	}
	if mem, err := c.meminfo(); err == nil {
		s.MemAvailable = mem["MemAvailable"]
	}
	for _, res := range []string{"io", "memory"} {
		if b, err := c.path("/proc/pressure/" + res).ReadFile(); err == nil {
			for _, line := range strings.Split(string(b), "\n") {
				f := strings.Fields(line)
				if len(f) < 2 || !strings.HasPrefix(f[1], "avg10=") {
					continue
				}
				v, _ := strconv.ParseFloat(strings.TrimPrefix(f[1], "avg10="), 64)
				s.PSI[res+"."+f[0]] = v
			}
		}
	}
	for _, pool := range pools {
		ps := &PoolSample{Vdevs: iostats.take(pool)}
		if b, err := c.path("/proc/spl/kstat/zfs/" + pool + "/txgs").ReadFile(); err == nil {
			if txgs, err := zfsparse.ParseTxgs(b); err == nil {
				last, seen := lastTxg[pool]
				for _, t := range txgs {
					// The first read is history from before the recording: only note where it ends.
					if seen && t.Txg > last {
						ps.Txgs = append(ps.Txgs, t)
					}
					if t.Txg > lastTxg[pool] {
						lastTxg[pool] = t.Txg
					}
				}
				if !seen {
					lastTxg[pool] += 0 // mark the pool as seen even if it had no committed txgs
				}
			}
		}
		s.Pools[pool] = ps
	}
	return s
}
