package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

// compatDaemon is a daemon with the images "base" (VOLUME /data, EXPOSE 80)
// and "child", which was built from base.
func compatDaemon(t *testing.T) *Server {
	t.Helper()
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layer := func() string {
		id := "sha256:" + container.NewID()
		os.MkdirAll(filepath.Dir(store.LayerPath(id)), 0o755)
		os.WriteFile(store.LayerPath(id), make([]byte, 10), 0o644)
		return id
	}
	a, b := layer(), layer()
	save := func(name string, labels map[string]string, layers ...string) {
		im := &image.Image{ID: "sha256:" + container.NewID(), Names: []string{image.NormalizeName(name)}}
		im.Config.RootFS.Type, im.Config.RootFS.DiffIDs = "layers", layers
		im.Config.Config.Labels = labels
		im.Config.Created = time.Now().Format(time.RFC3339Nano)
		im.Config.Config.Volumes = map[string]struct{}{"/data": {}}
		im.Config.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}}
		im.RawConfig, _ = json.Marshal(im.Config)
		if err := store.Save(im); err != nil {
			t.Fatal(err)
		}
	}
	save("base", map[string]string{"from": "base"}, a)
	save("child", nil, a, b)
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return NewServer(d)
}

func create(t *testing.T, s *Server, name, body string) string {
	t.Helper()
	return call(t, s, "POST", "/containers/create?name="+name, body, 201)["Id"].(string)
}

func TestVolumesOfContainers(t *testing.T) {
	s := compatDaemon(t)
	// The image's VOLUME /data and -v /cache get anonymous volumes that are
	// filled from the image; named volumes too, unless nocopy.
	id := create(t, s, "a", `{"Image":"base","Volumes":{"/cache":{}},"HostConfig":{
		"Binds":["named:/named","quiet:/quiet:ro,nocopy","/host/dir:/bound"],
		"Mounts":[{"Type":"volume","Target":"/anon"},{"Type":"volume","Source":"m","Target":"/m","VolumeOptions":{"NoCopy":true}}]}}`)
	c, _ := s.D.Lookup(id)
	got := map[string]mount{}
	for _, m := range c.mounts {
		got[m.Guest] = m
	}
	for p, want := range map[string]struct{ copyUp, anon bool }{
		"/data": {true, true}, "/cache": {true, true}, "/named": {true, false}, "/quiet": {false, false},
		"/bound": {false, false}, "/anon": {true, true}, "/m": {false, false},
	} {
		m, ok := got[p]
		if !ok {
			t.Errorf("%s: not mounted", p)
			continue
		}
		v, _ := s.D.volume(m.Volume)
		_, anon := v.labelsOrNil()[anonymousLabel]
		if m.CopyUp != want.copyUp || anon != want.anon {
			t.Errorf("%s: copy-up %v, anonymous %v", p, m.CopyUp, anon)
		}
	}
	if !got["/quiet"].ReadOnly {
		t.Error("/quiet is not read-only")
	}
	insp := call(t, s, "GET", "/containers/a/json", "", 200)
	if n := len(insp["Mounts"].([]any)); n != 7 {
		t.Errorf("%d mounts in inspect", n)
	}

	// A path that is mounted already gets no anonymous volume.
	create(t, s, "b", `{"Image":"base","HostConfig":{"Binds":["mine:/data"]}}`)
	b, _ := s.D.Lookup("b")
	if len(b.mounts) != 1 || b.mounts[0].Volume != "mine" {
		t.Errorf("mounts of b: %+v", b.mounts)
	}

	// --volumes-from takes all mounts, read-only with :ro.
	create(t, s, "c", `{"Image":"child","HostConfig":{"VolumesFrom":["a:ro"]}}`)
	cc, _ := s.D.Lookup("c")
	if len(cc.mounts) != 7 {
		t.Errorf("mounts of c: %+v", cc.mounts)
	}
	for _, m := range cc.mounts {
		if !m.ReadOnly || m.CopyUp {
			t.Errorf("mount of c: %+v", m)
		}
	}
	call(t, s, "POST", "/containers/create?name=d", `{"Image":"base","HostConfig":{"VolumesFrom":["nobody"]}}`, 404)
	call(t, s, "POST", "/containers/create?name=d", `{"Image":"base","HostConfig":{"VolumesFrom":["a:xx"]}}`, 400)

	// docker rm -v removes the anonymous volumes no other container uses.
	vols := func() []string { return names(call(t, s, "GET", "/volumes", "", 200)["Volumes"]) }
	before := len(vols())
	call(t, s, "DELETE", "/containers/a?v=1", "", 204)
	if n := len(vols()); n != before {
		t.Errorf("volumes that c still uses were removed: %d of %d left", n, before)
	}
	call(t, s, "DELETE", "/containers/c?v=1", "", 204)
	left := vols()
	for _, v := range left {
		if vv, _ := s.D.volume(v); vv != nil {
			if _, anon := vv.Labels[anonymousLabel]; anon && v != b.mounts[0].Volume {
				t.Errorf("anonymous volume %s is left", v)
			}
		}
	}
	for _, v := range []string{"named", "quiet", "m", "mine"} {
		if !slices.Contains(left, v) {
			t.Errorf("named volume %s was removed", v)
		}
	}
	// Without -v they stay.
	create(t, s, "e", `{"Image":"base"}`)
	n := len(vols())
	call(t, s, "DELETE", "/containers/e", "", 204)
	if len(vols()) != n {
		t.Error("docker rm without -v removed a volume")
	}
}

func (v *volume) labelsOrNil() map[string]string {
	if v == nil {
		return nil
	}
	return v.Labels
}

func TestHostConfigChecks(t *testing.T) {
	s := compatDaemon(t)
	for _, body := range []string{
		`{"Image":"base","HostConfig":{"NetworkMode":"container:other"}}`,
		`{"Image":"base","HostConfig":{"Sysctls":{"vm.swappiness":"1"}}}`,
		`{"Image":"base","HostConfig":{"Sysctls":{"kernel.hostname":"x"}}}`,
		`{"Image":"base","HostConfig":{"NetworkMode":"host","Sysctls":{"net.core.somaxconn":"1"}}}`,
		`{"Image":"base","HostConfig":{"Ulimits":[{"Name":"bogus","Soft":1,"Hard":1}]}}`,
		`{"Image":"base","HostConfig":{"Ulimits":[{"Name":"nofile","Soft":2,"Hard":1}]}}`,
		`{"Image":"base","HostConfig":{"Dns":["not-an-ip"]}}`,
		`{"Image":"base","HostConfig":{"Tmpfs":{"/t":"size=lots"}}}`,
	} {
		call(t, s, "POST", "/containers/create", body, 400)
	}
	r := call(t, s, "POST", "/containers/create", `{"Image":"base","HostConfig":{"NetworkMode":"host","PortBindings":{"80/tcp":[{}]},"PidMode":"host",
		"Sysctls":{"kernel.shmmax":"1","fs.mqueue.msg_max":"1"}}}`, 201)
	call(t, s, "POST", "/containers/create", `{"Image":"base","HostConfig":{"Sysctls":{"net.ipv4.ip_forward":"1","kernel.domainname":"x"}}}`, 201)
	r = call(t, s, "POST", "/containers/create", `{"Image":"base","HostConfig":{"NetworkMode":"host","PortBindings":{"80/tcp":[{}]},"PidMode":"host"}}`, 201)
	w := r["Warnings"].([]any)
	if len(w) != 2 || !strings.Contains(w[0].(string), "Published ports are discarded") || !strings.Contains(w[1].(string), "PID") {
		t.Errorf("warnings: %v", w)
	}
}

func TestSpecOfHostConfig(t *testing.T) {
	s := compatDaemon(t)
	id := create(t, s, "a", `{"Image":"base","HostConfig":{"Init":true,"PidsLimit":50,"ReadonlyRootfs":true,"ShmSize":1048576,
		"Ulimits":[{"Name":"nofile","Soft":100,"Hard":200},{"Name":"nproc","Soft":-1,"Hard":-1}],
		"Sysctls":{"net.core.somaxconn":"512"},"Dns":["9.9.9.9"],"DnsSearch":["example.com"],"DnsOptions":["ndots:1"],
		"GroupAdd":["audio"],"Tmpfs":{"/run":"size=64k,mode=755","/":""},
		"Mounts":[{"Type":"tmpfs","Target":"/scratch","TmpfsOptions":{"SizeBytes":4096,"Mode":1049087}}]}}`)
	c, _ := s.D.Lookup(id)
	spec, err := c.spec()
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Init || spec.PidsLimit != 50 || !spec.ReadOnly || spec.ShmSize != 1<<20 || !spec.MemFS {
		t.Errorf("spec: %+v", spec)
	}
	if spec.Rlimits[7] != [2]uint64{100, 200} || spec.Rlimits[6] != [2]uint64{^uint64(0), ^uint64(0)} {
		t.Errorf("rlimits: %v", spec.Rlimits)
	}
	if spec.Sysctls["net.core.somaxconn"] != "512" || !slices.Equal(spec.DNS, []string{"9.9.9.9"}) ||
		!slices.Equal(spec.DNSSearch, []string{"example.com"}) || !slices.Equal(spec.DNSOptions, []string{"ndots:1"}) ||
		!slices.Equal(spec.Groups, []string{"audio"}) {
		t.Errorf("spec: %+v", spec)
	}
	want := []container.Tmpfs{{Path: "/", Size: 0}, {Path: "/run", Size: 64 << 10, Mode: 0o755}, {Path: "/scratch", Size: 4096, Mode: 0o1777}}
	if !slices.Equal(spec.Tmpfs, want) {
		t.Errorf("tmpfs: %+v", spec.Tmpfs)
	}
	insp := call(t, s, "GET", "/containers/a/json", "", 200)["HostConfig"].(map[string]any)
	if insp["Init"] != true || insp["ReadonlyRootfs"] != true || insp["PidsLimit"].(float64) != 50 {
		t.Errorf("inspect: %v", insp)
	}

	// Networks: none has only loopback, host publishes every port.
	for mode, check := range map[string]func(container.Spec) bool{
		"none": func(sp container.Spec) bool { return sp.NoNetwork && len(sp.Publish) == 0 },
		"host": func(sp container.Spec) bool { return sp.HostNetwork == "127.0.0.1" && len(sp.Publish) == 0 },
	} {
		id := create(t, s, mode, `{"Image":"base","HostConfig":{"NetworkMode":"`+mode+`","PortBindings":{"80/tcp":[{"HostPort":"8080"}]}}}`)
		c, _ := s.D.Lookup(id)
		sp, err := c.spec()
		if err != nil || !check(sp) {
			t.Errorf("%s: %+v %v", mode, sp, err)
		}
		if p := c.ports(); len(p) != 0 {
			t.Errorf("%s: ports %v", mode, p)
		}
	}

	// -P publishes every exposed port on a free port.
	id = create(t, s, "p", `{"Image":"base","ExposedPorts":{"53/udp":{}},"HostConfig":{"PublishAllPorts":true,"PortBindings":{"80/tcp":[{"HostPort":"8080"}]}}}`)
	c, _ = s.D.Lookup(id)
	sp, err := c.spec()
	if err != nil {
		t.Fatal(err)
	}
	if sp.Publish[80] != "127.0.0.1:8080" || sp.PublishUDP[53] != "127.0.0.1:0" {
		t.Errorf("publish: %v %v", sp.Publish, sp.PublishUDP)
	}
}
