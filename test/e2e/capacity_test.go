//go:build integration && bench

package e2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/blameharry/hanrel/internal/data"
	"github.com/blameharry/hanrel/internal/deploy"
	"github.com/blameharry/hanrel/internal/store"
)

// The design's reference box, and how many awake previews it should hold
// beside production. A 32 GB machine shows about 31 GiB.
const (
	refMemory = 31 << 30
	refCPUs   = 8
	refTarget = 20

	poolSize    = 5   // connections each preview's API holds open (testdata/capacity)
	sharedConns = 210 // of the preview Postgres (internal/data)
	sharedMem   = 768 << 20
)

// usage is what something used over a window.
type usage struct {
	mem int64   // bytes: the mean, without file cache nobody used lately
	cpu float64 // cores
}

func (u usage) add(v usage) usage     { return usage{u.mem + v.mem, u.cpu + v.cpu} }
func (u usage) sub(v usage) usage     { return usage{u.mem - v.mem, u.cpu - v.cpu} }
func (u usage) times(f float64) usage { return usage{int64(float64(u.mem) * f), u.cpu * f} }
func (u usage) String() string        { return fmt.Sprintf("%.0f MiB | %.3f", float64(u.mem)/(1<<20), u.cpu) }
func sum(us map[string]usage) (s usage) {
	for _, u := range us {
		s = s.add(u)
	}
	return s
}

// model is what the measurement says of a box: base is used with no preview
// awake, shared by the first of a project's previews, each by every one.
type model struct{ base, shared, each usage }

func (m model) at(n int) usage { return m.base.add(m.shared).add(m.each.times(float64(n))) }

// fit is how many awake previews of one project leave a tenth of total free,
// which is where hanrel stops starting them.
func (m model) fit(total int64) int {
	return max(0, int((total*9/10-m.base.mem-m.shared.mem)/max(1, m.each.mem)))
}

// noise is what the box used at the end, with every preview stopped, beyond
// what it used before the first: other work, if it is much. quiet is whether
// the whole box numbers can be trusted.
func noise(alone, awake, stopped usage) (left usage, quiet bool) {
	left = stopped.sub(alone)
	grew := awake.sub(alone)
	return left, max(left.mem, -left.mem) <= max(grew.mem/5, 100<<20) && max(left.cpu, -left.cpu) <= 0.25
}

// cpuBound is whether the box had no CPU to spare.
func cpuBound(all usage, cpus int) bool { return all.cpu > .8*float64(cpus) }

func TestCapacityModel(t *testing.T) {
	if cpuBound(usage{cpu: 3.1}, 4) || !cpuBound(usage{cpu: 3.3}, 4) {
		t.Error("the CPU limit is not at 80%")
	}
	if _, quiet := noise(usage{2 << 30, .2}, usage{6 << 30, 1}, usage{2<<30 + 200<<20, .3}); !quiet {
		t.Error("a box that went back to where it was is noisy")
	}
	for _, x := range []usage{{2<<30 + 1<<30, .2}, {2 << 30, 1.9}} {
		if _, quiet := noise(usage{2 << 30, .2}, usage{6 << 30, 1}, x); quiet {
			t.Errorf("%v left at the end is quiet", x)
		}
	}

	m := model{base: usage{2 << 30, 1}, shared: usage{1 << 30, .5}, each: usage{1 << 30, .25}}
	if got := m.fit(20 << 30); got != 15 {
		t.Errorf("fit = %d, want 15", got)
	}
	if got := m.at(4); got != (usage{7 << 30, 2.5}) {
		t.Errorf("at 4 = %v", got)
	}
	if (model{base: usage{mem: 9 << 30}}).fit(1<<30) != 0 {
		t.Error("a full box fits some")
	}
}

// box measures one machine: its containers, and the whole of it.
type box struct {
	cli    *client.Client
	window time.Duration
	// role names a container: "web", "postgres (shared)" and so on, and whether
	// it is one of a preview's; "" leaves it out.
	role func(name string) string
}

// sample is one state of the box over a window.
type sample struct {
	roles map[string]usage
	n     map[string]int // containers of each role
	box   usage          // everything, hanrel and the system included
}

// stats reads a container's cgroup through Docker.
func (b box) stats(ctx context.Context, id string) (mem int64, cpu time.Duration, err error) {
	res, err := b.cli.ContainerStats(ctx, id, client.ContainerStatsOptions{})
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = res.Body.Close() }()
	var s container.StatsResponse
	if err := json.NewDecoder(res.Body).Decode(&s); err != nil {
		return 0, 0, err
	}
	used, cache := s.MemoryStats.Usage, s.MemoryStats.Stats["inactive_file"]
	return int64(used - min(cache, used)), time.Duration(s.CPUStats.CPUUsage.TotalUsage), nil //nolint:gosec // G115: sizes and times far below the limit
}

// system reads the whole machine: memory in use, its total, and CPU time spent.
// Off Linux it asks the machine Docker runs on.
func system(t *testing.T) (used, total int64, busy time.Duration) {
	t.Helper()
	b, err := os.ReadFile("/proc/meminfo")
	s, serr := os.ReadFile("/proc/stat")
	text := string(b) + string(s)
	if err != nil || serr != nil {
		text = dockerOut(t, "run", "--rm", "alpine:3", "cat", "/proc/meminfo", "/proc/stat")
	}
	var avail int64
	for line := range strings.Lines(text) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.ParseInt(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			total = n << 10
		case "MemAvailable:":
			avail = n << 10
		case "cpu": // user nice system idle iowait irq softirq steal, in 1/100 s
			for i, x := range f[1:min(9, len(f))] {
				if v, _ := strconv.ParseInt(x, 10, 64); i != 3 && i != 4 {
					busy += time.Duration(v) * 10 * time.Millisecond
				}
			}
		}
	}
	return total - avail, total, busy
}

// measure watches the box for its window.
func (b box) measure(t *testing.T) sample {
	t.Helper()
	const ticks = 5
	type seen struct {
		role       string
		mem        int64
		first, end time.Duration
	}
	cs := map[string]*seen{}
	ctx := context.Background()
	list, err := b.cli.ContainerList(ctx, client.ContainerListOptions{Filters: client.Filters{}.Add("label", "hanrel=1")}) // paused ones too
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list.Items {
		if r := b.role(strings.TrimPrefix(c.Names[0], "/")); r != "" {
			cs[c.ID] = &seen{role: r}
		}
	}
	var used int64
	_, _, busy0 := system(t)
	start := time.Now()
	for i := range ticks {
		for id, c := range cs {
			mem, cpu, err := b.stats(ctx, id)
			if err != nil {
				t.Fatalf("stats of a %s: %v", c.role, err)
			}
			if i == 0 {
				c.first = cpu
			}
			c.mem, c.end = c.mem+mem/ticks, cpu
		}
		u, _, _ := system(t)
		used += u / ticks
		if i < ticks-1 {
			time.Sleep(b.window / (ticks - 1))
		}
	}
	_, _, busy1 := system(t)
	took := time.Since(start).Seconds()
	s := sample{roles: map[string]usage{}, n: map[string]int{}, box: usage{used, (busy1 - busy0).Seconds() / took}}
	for _, c := range cs {
		s.roles[c.role] = s.roles[c.role].add(usage{c.mem, (c.end - c.first).Seconds() / took})
		s.n[c.role]++
	}
	return s
}

// traffic asks each host for a page or the API route every other second, in
// turn, until stop, which returns how many requests there were and failed.
func (h harness) traffic(hosts []string) (stop func() (n, failed int)) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	n, failed := 0, 0
	for i, host := range hosts {
		wg.Go(func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			time.Sleep(time.Duration(i) * 2 * time.Second / time.Duration(len(hosts))) // spread out
			for k := 0; ; k++ {
				err := h.ask(host, []string{"/", "/work"}[k%2])
				mu.Lock()
				n++
				if err != nil {
					failed++
				}
				mu.Unlock()
				select {
				case <-done:
					return
				case <-t.C:
				}
			}
		})
	}
	return func() (int, int) { close(done); wg.Wait(); return n, failed }
}

func (h harness) ask(host, path string) error {
	req, err := http.NewRequest(http.MethodGet, h.proxy+path, nil)
	if err != nil {
		return err
	}
	req.Host = host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err == nil && (resp.StatusCode != http.StatusOK || (path == "/work" && !strings.Contains(string(b), `"hits"`))) {
		err = fmt.Errorf("%s%s: %d %.200s", host, path, resp.StatusCode, b)
	}
	return err
}

// capacityRepo is testdata/capacity with the bench's Next.js app in web/, and a
// route in it that calls the private API.
func capacityRepo(t *testing.T) (dir, head string) {
	t.Helper()
	dir = repo(t, "capacity")
	if err := os.CopyFS(filepath.Join(dir, "web"), os.DirFS(filepath.Join("testdata", "next-bench"))); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "web", "app", "work"), 0o750); err != nil {
		t.Fatal(err)
	}
	const route = `export const dynamic = "force-dynamic";
export async function GET() {
  const r = await fetch("http://api:4000/", { cache: "no-store" });
  return new Response(await r.text(), { status: r.status });
}
`
	if err := os.WriteFile(filepath.Join(dir, "web", "app", "work", "route.ts"), []byte(route), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	git(t, dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "web")
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output() //nolint:gosec // G204: fixed binary, test temp dir
	if err != nil {
		t.Fatal(err)
	}
	return dir, strings.TrimSpace(string(out))
}

// TestCapacity measures what awake, paused and stopped full-stack previews cost
// beside production: each is a Next.js app, a private API with five open
// Postgres connections, a database on the project's shared preview Postgres and
// a Redis. It adds previews until the box is nearly full, or there are
// HANREL_CAPACITY_PREVIEWS (20) of them. The report says what that means for the
// reference box, and goes to HANREL_CAPACITY_REPORT too if that is set.
func TestCapacity(t *testing.T) {
	most, window := refTarget, time.Minute
	if s := os.Getenv("HANREL_CAPACITY_PREVIEWS"); s != "" {
		var err error
		if most, err = strconv.Atoi(s); err != nil || most < 2 {
			t.Fatal("HANREL_CAPACITY_PREVIEWS: must be a number, 2 or more")
		}
	}
	if s := os.Getenv("HANREL_CAPACITY_WINDOW"); s != "" {
		var err error
		if window, err = time.ParseDuration(s); err != nil {
			t.Fatal(err)
		}
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cli.Close() }()
	before, total, _ := system(t)

	dir := t.TempDir()
	var d *deploy.Deployer
	h, stopServe := startServe(t, dir, func(x *deploy.Deployer) { d = x })
	t.Cleanup(func() { _ = stopServe() })
	src, head := capacityRepo(t)
	var p store.Project
	h.call(t, "POST", "/api/projects", map[string]any{"name": project, "repoUrl": src}, &p)
	t.Cleanup(func() { cleanup(t, dir, p.ID) })
	t.Cleanup(func() { removeDatabases(t, dir) }) // before the network goes
	t.Cleanup(func() { _ = stopServe() })
	var res struct{ Deploys []store.Deploy }
	h.call(t, "POST", "/api/projects/"+project+"/releases", map[string]any{}, &res)
	for _, dep := range res.Deploys {
		for deadline := time.Now().Add(15 * time.Minute); dep.Status != "live"; time.Sleep(time.Second) {
			if h.call(t, "GET", "/api/deploys/"+dep.ID, nil, &dep); dep.Status == "failed" || time.Now().After(deadline) {
				t.Fatalf("deploy = %+v\n%s", dep, h.text(t, "/api/deploys/"+dep.ID+"/logs?type=build"))
			}
		}
	}
	// Builds are not part of this: hanrel stops their containers when idle.
	noBuilders := func() {
		for _, name := range []string{teamBuilder, "hanrel-bkp-" + p.ID} {
			_ = exec.Command("docker", "stop", "-t", "5", name).Run() //nolint:gosec // G204: fixed docker binary, no shell, hanrel's own names
		}
	}
	b := box{cli: cli, window: window, role: roles(t, d, p)}
	hosts := []string{host}
	watch := func(what string) sample {
		t.Helper()
		noBuilders()
		stop := h.traffic(hosts)
		time.Sleep(window / 4) // settle
		s := b.measure(t)
		if n, failed := stop(); failed > 0 {
			t.Errorf("%s: %d of %d requests failed", what, failed, n)
		}
		return s
	}
	alone := watch("production alone")

	var first sample
	n, why := 0, "the number asked for"
	for last := alone.box.mem; n < most; {
		git(t, src, "branch", branchOf(n+1), head)
		if err := h.addPreview(d, p, head, n+1); err != nil {
			t.Fatalf("preview %d: %v", n+1, err)
		}
		n++
		label, err := deploy.PreviewLabel(project, branchOf(n))
		if err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, deploy.PreviewHost(label, "localtest"))
		for _, path := range []string{"/", "/work"} {
			if err := h.ask(hosts[n], path); err != nil {
				t.Fatal(err)
			}
		}
		noBuilders()
		if n == 1 {
			first = watch("one preview")
		}
		used, _, _ := system(t)
		t.Logf("%d awake: %d of %d MiB in use", n, used>>20, total>>20)
		if total-used-(used-last) < total/8 && n > 1 { // before hanrel's own limit, a tenth
			why = "the memory: the next one would leave less than an eighth of it free, a little above the tenth where hanrel itself starts none"
			break
		}
		last = used
	}
	awake := watch("all awake")

	m, ok := d.Data.(*data.Manager)
	if !ok {
		t.Fatal("serve's databases are not a data.Manager")
	}
	sleep := func(want string, ats ...time.Duration) sample {
		t.Helper()
		for _, at := range ats {
			d.SleepTick(context.Background(), time.Now().Add(at))
			m.SleepServers(context.Background(), time.Now().Add(at))
		}
		in := 0
		for name := range strings.FieldsSeq(dockerOut(t, "ps", "-a", "--filter", "label=hanrel=1", "--filter", "status="+want, "--format", "{{.Names}}")) {
			if r := b.role(name); r == sharedRole || strings.HasPrefix(r, previewPrefix) {
				in++
			}
		}
		if in != 3*n+1 {
			t.Fatalf("%d of the previews' containers are %s, want %d", in, want, 3*n+1)
		}
		time.Sleep(window / 4)
		return b.measure(t)
	}
	hosts = hosts[:1]
	stop := h.traffic(hosts)
	paused := sleep("paused", 6*time.Minute)
	stopped := sleep("exited", 6*time.Minute, time.Hour)
	if _, failed := stop(); failed > 0 {
		t.Errorf("production failed %d times while previews slept", failed)
	}
	if got := previews(stopped); got.mem != 0 {
		t.Errorf("stopped previews still have containers with %v", got)
	}

	report := capacityReport(n, why, before, total, runtime.NumCPU(), window, alone, first, awake, paused, stopped)
	t.Log("\n" + report)
	if path := os.Getenv("HANREL_CAPACITY_REPORT"); path != "" {
		if err := os.WriteFile(path, []byte(report), 0o644); err != nil { //nolint:gosec // G306, G703: a report for the CI job to read, where the caller says
			t.Fatal(err)
		}
	}
}

func branchOf(n int) string { return fmt.Sprintf("load-%d", n) }

// addPreview deploys preview n, all its services at once as a push does.
func (h harness) addPreview(d *deploy.Deployer, p store.Project, head string, n int) error {
	deps, err := d.PreparePreview(context.Background(), p.ID, deploy.PreviewDeploy{Preview: store.Preview{Branch: branchOf(n)}, SHA: head})
	if err != nil {
		return err
	}
	errs := make([]error, len(deps))
	var wg sync.WaitGroup
	for i, dep := range deps {
		wg.Go(func() { _, errs[i] = d.Execute(context.Background(), dep) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Roles of a preview's own containers, and the one its project's share.
const (
	previewPrefix = "preview: "
	sharedRole    = "shared by the previews: Postgres"
)

// roles names the containers of p by what the store knows, and nobody else's.
func roles(t *testing.T, d *deploy.Deployer, p store.Project) func(string) string {
	return func(name string) string {
		t.Helper()
		dbs, err := d.Store.ListDatabases(p.ID)
		servers, serr := d.Store.PreviewServers()
		own, perr := d.Store.PreviewDatabases("")
		live, lerr := d.Store.ListLiveDeploys()
		if err := errors.Join(err, serr, perr, lerr); err != nil {
			t.Fatal(err)
		}
		for _, x := range dbs {
			if name == data.Container(x.ID) {
				return "production: " + map[string]string{store.Postgres: "Postgres", store.Redis: "Redis"}[x.Engine]
			}
		}
		for _, x := range servers {
			if name == data.Container(x.ID) {
				return sharedRole
			}
		}
		for _, x := range own {
			if name == data.Container(x.ID) {
				return previewPrefix + "Redis"
			}
		}
		for _, x := range live {
			if !strings.HasSuffix(name, x.ID) {
				continue
			}
			svc, err := d.Store.GetService(x.ProjectID, x.ServiceID)
			if err != nil {
				t.Fatal(err)
			}
			what := map[string]string{"web": "Next.js", "api": "private API"}[svc.Name]
			if x.PreviewID != "" {
				return previewPrefix + what
			}
			return "production: " + what
		}
		return ""
	}
}

// previews sums what previews use in s, the shared server included.
func previews(s sample) usage {
	var u usage
	for r, x := range s.roles {
		if r == sharedRole || strings.HasPrefix(r, previewPrefix) {
			u = u.add(x)
		}
	}
	return u
}

func capacityReport(n int, why string, before, total int64, cpus int, window time.Duration, alone, first, awake, paused, stopped sample) string {
	var b strings.Builder
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(&b, format+"\n", args...) }
	per := 1 / float64(n)
	// What the box uses beyond the containers' own memory: Docker's process for
	// each, networks, page tables, hanrel's proxy and stores.
	outside := func(s sample) usage {
		return s.box.sub(alone.box).sub(sum(s.roles).sub(sum(alone.roles)))
	}
	// The shared Postgres grows with each preview's connections.
	grows := awake.roles[sharedRole].sub(first.roles[sharedRole]).times(1 / float64(max(1, n-1)))
	own := previews(awake).sub(awake.roles[sharedRole]).times(per)
	m := model{base: alone.box, shared: first.roles[sharedRole].sub(grows), each: own.add(grows).add(outside(awake).times(per))}

	p("## Preview capacity\n\n### Measured\n")
	p("%d awake previews of one project beside its production, on %d CPUs and %.1f GiB; stopped adding at %d because of %s. Every app got a request each 2 s. Windows of %v. Memory is without file cache nobody used lately; CPU is in cores.\n", n, cpus, float64(total)/(1<<30), n, why, window)
	if cpuBound(awake.box, cpus) {
		p("**The CPU was the limit:** with all awake %.1f of %d cores were busy. Requests got slower, so each preview would have used more CPU than is shown here, and memory alone does not say how many fit.\n", awake.box.cpu, cpus)
	}
	p("| Each | Containers | Awake, MiB | cores | Paused, MiB | cores |\n|---|---|---|---|---|---|")
	names := slices.SortedFunc(maps.Keys(awake.roles), func(x, y string) int {
		return cmp.Or(cmp.Compare(y[:4], x[:4]), cmp.Compare(awake.roles[y].mem, awake.roles[x].mem))
	})
	for _, r := range names {
		c := 1 / float64(awake.n[r])
		p("| %s | %d | %v | %v |", r, awake.n[r], awake.roles[r].times(c), paused.roles[r].times(c))
	}
	p("\n| Whole box | MiB | cores |\n|---|---|---|")
	p("| before hanrel started | %.0f | |", float64(before)/(1<<20))
	for _, x := range []struct {
		what string
		s    sample
	}{{"production alone", alone}, {"with 1 awake preview", first}, {fmt.Sprintf("with %d awake", n), awake}, {fmt.Sprintf("with %d paused", n), paused}, {fmt.Sprintf("with %d stopped", n), stopped}} {
		p("| %s | %v |", x.what, x.s.box)
	}

	p("\nPer awake preview, from those:\n\n| Part | MiB | cores |\n|---|---|---|")
	parts := map[string]usage{"shared Postgres, growth per preview": grows, "outside the containers (Docker, kernel, hanrel)": outside(awake).times(per)}
	for r, u := range awake.roles {
		if strings.HasPrefix(r, previewPrefix) {
			parts[strings.TrimPrefix(r, previewPrefix)] = u.times(per)
		}
	}
	for _, r := range slices.SortedFunc(maps.Keys(parts), func(x, y string) int { return cmp.Compare(parts[y].mem, parts[x].mem) }) {
		p("| %s | %v |", r, parts[r])
	}
	p("| **together** | %v |", m.each)
	p("| once per project: shared Postgres | %v |", m.shared)

	left, quiet := noise(alone.box, awake.box, stopped.box)
	if !quiet {
		p("\n**Not reliable:** with every preview stopped the box used %.0f MiB and %.2f cores more than before the first one, so something else was at work on it. The numbers of single containers hold; the whole box, what is outside the containers, and everything below do not.", float64(left.mem)/(1<<20), left.cpu)
	}

	at := m.at(refTarget)
	p("\n### Extrapolated to the reference box (%d CPUs, 32 GB)\n", refCPUs)
	p("Straight lines from the numbers above, not a measurement. Its memory is taken as %d GiB, of which hanrel keeps a tenth free. Its CPUs are taken to be as fast as these.\n", refMemory>>30)
	p("- %d awake previews and production: %.1f GiB of %.1f GiB, and %.1f of %d cores at this light traffic.", refTarget, float64(at.mem)/(1<<30), float64(refMemory)*.9/(1<<30), at.cpu, refCPUs)
	p("- Awake previews of one project that fit by memory: **%d**. Target: %d, which leaves %.1f GiB for each.", m.fit(refMemory), refTarget, float64(int64(refMemory)*9/10-m.base.mem-m.shared.mem)/refTarget/(1<<30))
	p("- The Postgres they share ends first: its %d connections are %d previews at %d each, and its %d MiB about %d at the growth above.", sharedConns, sharedConns/poolSize, poolSize, sharedMem>>20, (sharedMem-m.shared.mem)/max(1, grows.mem))
	p("- Not covered: builds (up to 2 GiB each while they run), heavier traffic, bigger apps, and previews of many projects (each project adds the shared Postgres once).")
	return b.String()
}
