package api

import (
	"slices"
	"testing"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

func projectServer(t *testing.T) *Server {
	t.Helper()
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := &image.Image{ID: "sha256:" + container.NewID(), Names: []string{image.NormalizeName("img")}, RawConfig: []byte("{}")}
	im.Config.Config.Cmd = []string{"/prog"}
	if err := store.Save(im); err != nil {
		t.Fatal(err)
	}
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return NewServer(d)
}

// compose creates a container of a service of project p, as docker compose
// does.
func compose(t *testing.T, s *Server, p, service, needs string, extra string) {
	t.Helper()
	call(t, s, "POST", "/containers/create?name="+p+"-"+service+"-1", `{"Image":"img","Labels":{"com.docker.compose.project":"`+p+
		`","com.docker.compose.service":"`+service+`","com.docker.compose.depends_on":"`+needs+`"}`+extra+`}`, 201)
}

func TestProjectLevels(t *testing.T) {
	s := projectServer(t)
	compose(t, s, "shop", "web", "api:service_started:false", "")
	compose(t, s, "shop", "api", "db:service_healthy:false,cache:service_started:false", "")
	compose(t, s, "shop", "db", "", "")
	compose(t, s, "shop", "cache", "", "")
	compose(t, s, "shop", "worker", "db:service_started:false,gone:service_started:false", "")
	compose(t, s, "shop", "a", "b:service_started:false", "") // a circle
	compose(t, s, "shop", "b", "a:service_started:false", "")
	compose(t, s, "other", "db", "", "")
	levels, err := s.D.projectLevels("shop")
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for _, l := range levels {
		var names []string
		for _, c := range l {
			names = append(names, c.Service())
		}
		got = append(got, names)
	}
	want := [][]string{{"cache", "db"}, {"api", "worker"}, {"web"}, {"a", "b"}}
	if !slices.EqualFunc(got, want, slices.Equal) {
		t.Errorf("levels %q, want %q", got, want)
	}
	if _, err := s.D.projectLevels("nothing"); err == nil {
		t.Error("a project that does not exist")
	}
	if _, err := s.D.projectLevels(""); err == nil {
		t.Error("containers without a project are no project")
	}
}

func TestRemoveProject(t *testing.T) {
	s := projectServer(t)
	call(t, s, "POST", "/networks/create", `{"Name":"shop_default","Labels":{"com.docker.compose.project":"shop"}}`, 201)
	call(t, s, "POST", "/volumes/create", `{"Name":"shop_data","Labels":{"com.docker.compose.project":"shop"}}`, 201)
	call(t, s, "POST", "/volumes/create", `{"Name":"mine"}`, 201)
	compose(t, s, "shop", "db", "", `,"HostConfig":{"NetworkMode":"shop_default","Binds":["shop_data:/data"]}`)
	compose(t, s, "shop", "web", "db:service_started:false", `,"HostConfig":{"NetworkMode":"shop_default"}`)
	compose(t, s, "other", "db", "", "")

	done, err := s.D.RemoveProject("shop", false)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(done.Containers, []string{"shop-db-1", "shop-web-1"}) || !slices.Equal(done.Networks, []string{"shop_default"}) || len(done.Volumes) != 0 {
		t.Errorf("removed %+v", done)
	}
	if _, err := s.D.Lookup("other-db-1"); err != nil {
		t.Error("the container of another project is gone")
	}
	var vols []string
	for _, v := range s.D.Volumes() {
		vols = append(vols, v.Name)
	}
	if !slices.Equal(vols, []string{"mine", "shop_data"}) {
		t.Errorf("volumes %q", vols)
	}

	compose(t, s, "shop", "db", "", `,"HostConfig":{"Binds":["shop_data:/data"]}`)
	if done, err := s.D.RemoveProject("shop", true); err != nil || !slices.Equal(done.Volumes, []string{"shop_data"}) {
		t.Errorf("with volumes: %+v, %v", done, err)
	}
}

// Ports on all addresses are shown as Docker shows them: 0.0.0.0.
func TestHostPortAllAddresses(t *testing.T) {
	s := projectServer(t)
	compose(t, s, "shop", "web", "", `,"HostConfig":{"PortBindings":{"80/tcp":[{"HostPort":"8099"}]}}`)
	c, err := s.D.Lookup("shop-web-1")
	if err != nil {
		t.Fatal(err)
	}
	b := PortBinding{HostPort: "8099"}
	if ip, port := c.hostPort(nil, 80, "tcp", b); ip != "127.0.0.1" || port != 8099 {
		t.Errorf("by default: %s:%d", ip, port)
	}
	c.allAddrs.Store(true) // as at a start with Daemon.PublishAll
	if ip, _ := c.hostPort(nil, 80, "tcp", b); ip != "0.0.0.0" {
		t.Errorf("all addresses, not listening yet: %s", ip)
	}
	for listened, want := range map[string]string{"[::]:8099": "0.0.0.0", "0.0.0.0:8099": "0.0.0.0", "127.0.0.1:8099": "127.0.0.1"} {
		if ip, _ := c.hostPort(map[string]string{"80/tcp": listened}, 80, "tcp", b); ip != want {
			t.Errorf("listening on %s: %s, want %s", listened, ip, want)
		}
	}
}
