package api

import (
	"encoding/json"
	"math/bits"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/image"
	"github.com/shibukawa/bacon/internal/kernel"
)

func hostConfig(t *testing.T, s string) HostConfig {
	t.Helper()
	var h HostConfig
	if err := json.Unmarshal([]byte(s), &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestHostConfigLimits(t *testing.T) {
	for in, want := range map[string]kernel.Limits{
		`{}`: {},
		`{"Memory":1048576,"NanoCpus":1500000000,"PidsLimit":9}`: {Memory: 1 << 20, CPUQuota: 150000, CPUPeriod: 100000, Pids: 9},
		`{"CpuQuota":50000}`:                           {CPUQuota: 50000},
		`{"CpuQuota":50000,"CpuPeriod":25000}`:         {CPUQuota: 50000, CPUPeriod: 25000},
		`{"CpusetCpus":"0-1,3","PidsLimit":-1}`:        {CPUQuota: 300000, CPUPeriod: 100000, Cpus: 0b1011},
		`{"CpusetCpus":"0-2,2","NanoCpus":1000000000}`: {CPUQuota: 100000, CPUPeriod: 100000, Cpus: 0b111},
	} {
		// A CPU set must name CPUs of this machine (CI runners may have 3).
		if want.Cpus != 0 && bits.Len64(uint64(want.Cpus)) > runtime.NumCPU() {
			t.Logf("%s: needs %d CPUs, this machine has %d", in, bits.Len64(uint64(want.Cpus)), runtime.NumCPU())
			continue
		}
		h := hostConfig(t, in)
		if err := h.check(); err != nil {
			t.Errorf("%s: %v", in, err)
		}
		if got := h.limits(); got != want {
			t.Errorf("%s: %+v, want %+v", in, got, want)
		}
	}
}

func TestHostConfigCheck(t *testing.T) {
	for in, want := range map[string]string{
		`{"NetworkMode":"container:x"}`:                                      "",
		`{"NetworkMode":"container:"}`:                                       "invalid container format",
		`{"NetworkMode":"container:x","PublishAllPorts":true}`:               "port publishing",
		`{"NetworkMode":"container:x","Dns":["1.1.1.1"]}`:                    "dns",
		`{"NanoCpus":-1}`:                                                    "negative",
		`{"NanoCpus":1,"CpuQuota":1}`:                                        "conflicting",
		`{"CpusetCpus":"2-1"}`:                                               "CPU list",
		`{"Memory":100,"MemorySwap":50}`:                                     "memoryswap",
		`{"ShmSize":-1}`:                                                     "SHM",
		`{"Ulimits":[{"Name":"files","Soft":1,"Hard":1}]}`:                   "ulimit type",
		`{"Ulimits":[{"Name":"nofile","Soft":2,"Hard":1}]}`:                  "hard limit",
		`{"Sysctls":{"vm.swappiness":"1"}}`:                                  "vm.swappiness",
		`{"Dns":["nowhere"]}`:                                                "nowhere",
		`{"Tmpfs":{"/t":"mode=999"}}`:                                        "mode=999",
		`{"Mounts":[{"Type":"image","Source":"x","Target":"/x"}]}`:           `"image"`,
		`{"Ulimits":[{"Name":"nofile","Soft":-1,"Hard":-1}]}`:                "",
		`{"Sysctls":{"net.core.somaxconn":"1","kernel.shmmax":"2"}}`:         "",
		`{"Dns":["1.1.1.1","::1"],"Tmpfs":{"/t":"size=1m"},"MemorySwap":-1}`: "",
	} {
		h := hostConfig(t, in)
		err := h.check()
		if want == "" && err != nil || want != "" && (code(err) != 400 || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v", in, err)
		}
	}
}

func TestHostConfigWarnings(t *testing.T) {
	for in, want := range map[string]string{
		// What the docker CLI sends without any flags.
		`{"MemorySwappiness":-1,"LogConfig":{"Type":"","Config":{}},"BlkioWeightDevice":[],"BlkioDeviceReadBps":null,"OomKillDisable":false,"PidsLimit":0,"IpcMode":"","Isolation":"","DeviceCgroupRules":null}`: "",
		`{"Memory":100,"MemorySwap":100}`:                       "",
		`{"CpuShares":512}`:                                     "--cpu-shares",
		`{"PidMode":"host"}`:                                    "--pid=host",
		`{"IpcMode":"private"}`:                                 "",
		`{"LogConfig":{"Type":"syslog"}}`:                       "syslog",
		`{"BlkioDeviceReadBps":[{"Path":"/dev/sda","Rate":1}]}`: "disk I/O",
	} {
		h := hostConfig(t, in)
		got := h.warnings()
		if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || !strings.Contains(got[0], want)) {
			t.Errorf("%s: %q", in, got)
		}
	}
}

func TestPublishAll(t *testing.T) {
	c := &Ctr{Image: &image.Image{}, Config: ContainerConfig{ExposedPorts: map[string]struct{}{"80/tcp": {}, "53/udp": {}}},
		Host: HostConfig{PortBindings: map[string][]PortBinding{"80/tcp": {{HostPort: "8080"}}}}}
	if got := c.portBindings(); len(got) != 1 {
		t.Errorf("without -P: %v", got)
	}
	c.Host.PublishAllPorts = true
	if got := c.portBindings(); got["80/tcp"][0].HostPort != "8080" || got["53/udp"][0].HostPort != "0" {
		t.Errorf("with -P: %v", got)
	}
	c.Host.NetworkMode = "none"
	if got := c.portBindings(); len(got) != 0 {
		t.Errorf("without a network: %v", got)
	}
}

// imageServer has the images "app", which declares a volume, and "child",
// which is built on it.
func imageServer(t *testing.T) *Server {
	t.Helper()
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]string{
		"app":   `{"config":{"Volumes":{"/data":{}},"Labels":{"from":"image"},"ExposedPorts":{"80/tcp":{}}},"rootfs":{"type":"layers","diff_ids":["sha256:a"]}}`,
		"child": `{"config":{},"rootfs":{"type":"layers","diff_ids":["sha256:a","sha256:b"]}}`,
	} {
		im := &image.Image{ID: "sha256:" + strings.Repeat(map[string]string{"app": "1", "child": "2"}[name], 64), RawConfig: []byte(cfg), Names: []string{image.NormalizeName(name)}}
		if err := json.Unmarshal([]byte(cfg), &im.Config); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(im); err != nil {
			t.Fatal(err)
		}
	}
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return NewServer(d)
}

func TestAnonymousVolumes(t *testing.T) {
	s := imageServer(t)
	create := func(name, body string) *Ctr {
		t.Helper()
		call(t, s, "POST", "/containers/create?name="+name, body, 201)
		c, err := s.D.Lookup(name)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a := create("a", `{"Image":"app","Volumes":{"/more":{}},"HostConfig":{"Binds":["named:/named"]}}`)
	at := map[string]string{}
	for _, m := range a.mounts {
		at[m.Guest] = m.Volume
	}
	if len(at) != 3 || at["/data"] == "" || at["/more"] == "" || at["/named"] != "named" {
		t.Fatalf("mounts: %+v", a.mounts)
	}
	// A mount of the user takes the place of the image's volume.
	b := create("b", `{"Image":"app","HostConfig":{"Binds":["mine:/data/"]}}`)
	if len(b.mounts) != 1 || b.mounts[0].Volume != "mine" {
		t.Errorf("mounts of b: %+v", b.mounts)
	}
	from := create("from", `{"Image":"child","HostConfig":{"VolumesFrom":["a:ro"]}}`)
	if len(from.mounts) != 3 {
		t.Errorf("volumes-from: %+v", from.mounts)
	}
	for _, m := range from.mounts {
		if m.Volume != at[m.Guest] || !m.ReadOnly {
			t.Errorf("volumes-from: %+v", m)
		}
	}
	call(t, s, "POST", "/containers/create", `{"Image":"child","HostConfig":{"VolumesFrom":["nobody"]}}`, 404)

	exists := func(v string) bool { _, err := s.D.volume(v); return err == nil }
	call(t, s, "DELETE", "/containers/a?v=1", "", 204)
	if !exists(at["/data"]) || !exists("named") {
		t.Error("a volume that another container uses is gone")
	}
	call(t, s, "DELETE", "/containers/from?v=1", "", 204)
	if exists(at["/data"]) || exists(at["/more"]) || !exists("named") {
		t.Error("rm -v must delete the anonymous volumes and only these")
	}
	c := create("c", `{"Image":"app"}`)
	call(t, s, "DELETE", "/containers/c", "", 204)
	if !exists(c.mounts[0].Volume) {
		t.Error("rm without -v deleted a volume")
	}
}

func TestContainerFilters(t *testing.T) {
	s := imageServer(t)
	call(t, s, "POST", "/networks/create", `{"Name":"net"}`, 201)
	call(t, s, "POST", "/containers/create?name=a", `{"Image":"app","Labels":{"x":"1"},"HostConfig":{"Binds":["vol:/v"],"NetworkMode":"net","PortBindings":{"443/tcp":[{"HostPort":"22443"}]}}}`, 201)
	time.Sleep(2 * time.Millisecond)
	call(t, s, "POST", "/containers/create?name=b", `{"Image":"child","HostConfig":{"NetworkMode":"none"}}`, 201)
	for f, want := range map[string]string{
		`{"name":["a"]}`: "a", `{"name":["^/b$"]}`: "b", `{"label":["from=image","x"]}`: "a",
		`{"ancestor":["app"]}`: "a b", `{"ancestor":["child"]}`: "b", `{"ancestor":["gone"]}`: "",
		`{"volume":["vol"]}`: "a", `{"volume":["/v"]}`: "a", `{"network":["net"]}`: "a", `{"network":["none"]}`: "b",
		`{"publish":["443"]}`: "a", `{"publish":["80"]}`: "", `{"expose":["70-90/tcp"]}`: "a", `{"expose":["80/udp"]}`: "",
		`{"before":["b"]}`: "a", `{"since":["a"]}`: "b", `{"status":["created"]}`: "a b", `{"status":["running"]}`: "",
		`{"exited":["0"]}`: "", `{"is-task":["true"]}`: "", `{"is-task":["false"]}`: "a b", `{"health":["none"]}`: "a b",
	} {
		var got []string
		for _, c := range call(t, s, "GET", "/containers/json"+filters(f)+"&all=1", "", 200)["list"].([]any) {
			got = append(got, strings.TrimPrefix(c.(map[string]any)["Names"].([]any)[0].(string), "/"))
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %q", f, got, want)
		}
	}
	for _, f := range []string{`{"nope":["x"]}`, `{"status":["asleep"]}`, `{"publish":["x"]}`, `{"exited":["x"]}`, `{"health":["x"]}`} {
		call(t, s, "GET", "/containers/json"+filters(f), "", 400)
		call(t, s, "POST", "/containers/prune"+filters(f), "", 400)
	}
	for _, f := range []string{`{"nope":["x"]}`} {
		call(t, s, "GET", "/images/json"+filters(f), "", 400)
		call(t, s, "GET", "/volumes"+filters(f), "", 400)
		call(t, s, "POST", "/images/prune"+filters(f), "", 400)
	}

	// prune keeps what the filters do not match.
	prune := func(f string) []string {
		l, _ := call(t, s, "POST", "/containers/prune"+filters(f), "", 200)["ContainersDeleted"].([]any)
		return strs(l)
	}
	if got := prune(`{"until":["1h"]}`); len(got) != 0 {
		t.Errorf("until: %v", got)
	}
	if got := prune(`{"label!":["x"]}`); len(got) != 1 {
		t.Errorf("label!: %v", got)
	}
	if _, err := s.D.Lookup("a"); err != nil {
		t.Error("the labelled container is gone")
	}
}

func TestInspectHostConfig(t *testing.T) {
	s := imageServer(t)
	r := call(t, s, "POST", "/containers/create?name=a", `{"Image":"child","HostConfig":{"CpuShares":5,"Ulimits":[{"Name":"nofile","Soft":10,"Hard":20}],"ShmSize":1048576,"ReadonlyRootfs":true,"GroupAdd":["audio"],"DnsSearch":["lan"],"PidsLimit":7,"Init":true}}`, 201)
	if w := r["Warnings"].([]any); len(w) != 1 {
		t.Errorf("warnings: %v", w)
	}
	h := call(t, s, "GET", "/containers/a/json", "", 200)["HostConfig"].(map[string]any)
	b, _ := json.Marshal([]any{h["CpuShares"], h["Ulimits"], h["ShmSize"], h["ReadonlyRootfs"], h["GroupAdd"], h["DnsSearch"], h["PidsLimit"], h["Init"]})
	if string(b) != `[5,[{"Hard":20,"Name":"nofile","Soft":10}],1048576,true,["audio"],["lan"],7,true]` {
		t.Errorf("inspect: %s", b)
	}
	call(t, s, "POST", "/containers/a/update", `{"Memory":104857600,"PidsLimit":3,"RestartPolicy":{"Name":"always"}}`, 200)
	h = call(t, s, "GET", "/containers/a/json", "", 200)["HostConfig"].(map[string]any)
	if h["Memory"] != 104857600.0 || h["PidsLimit"] != 3.0 || h["CpuShares"] != 5.0 || h["RestartPolicy"].(map[string]any)["Name"] != "always" {
		t.Errorf("after update: %v", h)
	}
	call(t, s, "POST", "/containers/a/update", `{"CpusetCpus":"x"}`, 400)
	call(t, s, "POST", "/containers/a/pause", "", 409)
	call(t, s, "POST", "/containers/a/unpause", "", 409)
}

func TestApplyChanges(t *testing.T) {
	cfg := ContainerConfig{Env: []string{"A=1", "P=/bin"}, Labels: map[string]string{"l": "1"}}
	err := applyChanges(&cfg, []string{"ENV A=2 B=$P/x", `CMD ["a","b c"]`, "ENTRYPOINT run me", "EXPOSE 80 53/udp", "USER me",
		"WORKDIR /w", "VOLUME /v", "LABEL l=2 m=3", "STOPSIGNAL SIGINT"})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(cfg.Env)
	b, _ := json.Marshal([]any{cfg.Env, cfg.Cmd, cfg.Entrypoint, cfg.ExposedPorts, cfg.User, cfg.WorkingDir, cfg.Volumes, cfg.Labels, cfg.StopSignal})
	want := `[["A=2","B=/bin/x","P=/bin"],["a","b c"],["/bin/sh","-c","run me"],{"53/udp":{},"80/tcp":{}},"me","/w",{"/v":{}},{"l":"2","m":"3"},"SIGINT"]`
	if string(b) != want {
		t.Errorf("got  %s\nwant %s", b, want)
	}
	for _, bad := range []string{"RUN x", "COPY a b", "NOPE", "EXPOSE x"} {
		if err := applyChanges(&cfg, []string{bad}); code(err) != 400 {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestInfo(t *testing.T) {
	s := imageServer(t)
	if err := image.SetRegistries(image.Registries{Insecure: []string{"reg.lan:5000", "10.0.0.0/8"}, Mirrors: []string{"https://mirror.lan"}}); err != nil {
		t.Fatal(err)
	}
	defer image.SetRegistries(image.Registries{})
	i := call(t, s, "GET", "/info", "", 200)
	if i["MemTotal"].(float64) < 1<<28 || i["NCPU"].(float64) < 1 || i["OperatingSystem"] == "" || i["Images"] != 2.0 {
		t.Errorf("info: %v", i)
	}
	rc := i["RegistryConfig"].(map[string]any)
	if rc["IndexConfigs"].(map[string]any)["reg.lan:5000"] == nil || rc["InsecureRegistryCIDRs"].([]any)[0] != "10.0.0.0/8" || rc["Mirrors"].([]any)[0] != "https://mirror.lan" {
		t.Errorf("registries: %v", rc)
	}
	t.Log(i["OperatingSystem"])
}

func TestHasBindOption(t *testing.T) {
	for s, want := range map[string]bool{"v:/data:nocopy": true, "v:/data:ro,nocopy": true, "v:/data": false, `C:\a:/data:nocopy`: true, "nocopy:/nocopy": false} {
		if hasBindOption(s, "nocopy") != want {
			t.Errorf("%s: want %v", s, want)
		}
	}
}

// Without a port of the host (-p 80, 127.0.0.1::80), each container gets a free
// one, as with Docker: two of them can publish the same port.
func TestPublishWithoutHostPort(t *testing.T) {
	s := imageServer(t)
	seen := map[string]bool{}
	for i, ip := range []string{"", "127.0.0.1"} {
		c := addCtr(t, s, "c"+strconv.Itoa(i), HostConfig{PortBindings: map[string][]PortBinding{"8080/tcp": {{HostIP: ip}}}}, NetworkingConfig{})
		spec, err := c.spec()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.D.claimPorts(c, spec.Publish, spec.PublishUDP); err != nil {
			t.Fatal(err)
		}
		addr := spec.Publish[8080]
		if seen[addr] || strings.HasSuffix(addr, ":0") || addr == "" {
			t.Errorf("the port of the host is %q", addr)
		}
		seen[addr] = true
	}
}

// With the writable layer in memory, the directories declared as volumes
// without a name stay in it; named volumes and bind mounts are kept.
func TestMemFSVolumes(t *testing.T) {
	s := imageServer(t)
	for i, body := range []string{
		`{"Image":"app","Labels":{"bacon.memfs":"true"},"Volumes":{"/more":{}},"HostConfig":{"Binds":["named:/named","` + jsonPath(t.TempDir()) + `:/bound"]}}`,
		`{"Image":"app","Volumes":{"/more":{}},"HostConfig":{"Tmpfs":{"/":""},"Binds":["named:/named","` + jsonPath(t.TempDir()) + `:/bound"]}}`,
		`{"Image":"app","Volumes":{"/more":{}},"HostConfig":{"Mounts":[{"Type":"tmpfs","Target":"/"}],"Binds":["named:/named","` + jsonPath(t.TempDir()) + `:/bound"]}}`,
	} {
		name := "m" + strconv.Itoa(i)
		call(t, s, "POST", "/containers/create?name="+name, body, 201)
		c, err := s.D.Lookup(name)
		if err != nil {
			t.Fatal(err)
		}
		at := map[string]string{}
		for _, m := range c.mounts {
			at[m.Guest] = m.Volume
		}
		if _, ok := at["/bound"]; len(at) != 2 || at["/named"] != "named" || !ok {
			t.Errorf("%s: mounts: %+v", name, c.mounts)
		}
	}
	vols := 0
	for _, v := range s.D.volumes() {
		if _, ok := v.Labels[anonymousLabel]; ok {
			vols++
		}
	}
	if vols != 0 {
		t.Errorf("%d anonymous volumes made", vols)
	}
	// An explicit false value does not enable it.
	call(t, s, "POST", "/containers/create?name=off", `{"Image":"app","Labels":{"bacon.memfs":"false"}}`, 201)
	if c, _ := s.D.Lookup("off"); len(c.mounts) != 1 || c.mounts[0].Guest != "/data" {
		t.Errorf("bacon.memfs=false: mounts: %+v", c.mounts)
	}
}

func jsonPath(p string) string { return strings.ReplaceAll(p, `\`, `\\`) }
