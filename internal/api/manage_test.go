package api

import (
	"reflect"
	"testing"
	"time"

	"github.com/shibukawa/bacon/internal/container"
	"github.com/shibukawa/bacon/internal/image"
)

func code(err error) int {
	if c, ok := err.(interface{ StatusCode() int }); ok {
		return c.StatusCode()
	}
	if err == nil {
		return 200
	}
	return 500
}

func TestManage(t *testing.T) {
	store, err := image.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	save := func(size int64, names ...string) *image.Image {
		im := &image.Image{ID: "sha256:" + container.NewID(), RawConfig: []byte("{}"), Size: size}
		for _, n := range names {
			im.Names = append(im.Names, image.NormalizeName(n))
		}
		if err := store.Save(im); err != nil {
			t.Fatal(err)
		}
		return im
	}
	used, free, bare := save(10, "used", "used:v2"), save(20, "free"), save(30)
	d, err := NewDaemon(store)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	s := NewServer(d)
	call(t, s, "POST", "/networks/create", `{"Name":"net","Labels":{"com.docker.compose.project":"shop"}}`, 201)
	call(t, s, "POST", "/containers/create?name=web", `{"Image":"used","HostConfig":{"Binds":["data:/data"],"NetworkMode":"net"}}`, 201)
	call(t, s, "POST", "/volumes/create", `{"Name":"spare","Labels":{"com.docker.compose.project":"shop"}}`, 201)
	c, err := d.Lookup("web")
	if err != nil {
		t.Fatal(err)
	}
	if c.StopTimeout() != 10*time.Second {
		t.Error("stop timeout", c.StopTimeout())
	}

	ims, err := d.Images()
	if err != nil || len(ims) != 3 {
		t.Fatalf("images: %+v, %v", ims, err)
	}
	for _, i := range ims {
		var names, users []string
		switch i.ID {
		case used.ID:
			names, users = []string{"used:latest", "used:v2"}, []string{"web"}
		case free.ID:
			names = []string{"free:latest"}
		}
		if !reflect.DeepEqual(i.Names, append([]string{}, names...)) || !reflect.DeepEqual(i.Containers, append([]string{}, users...)) {
			t.Errorf("image %+v, want names %v and containers %v", i, names, users)
		}
	}
	vols := d.Volumes()
	if len(vols) != 2 || vols[0].Name != "data" || !reflect.DeepEqual(vols[0].Containers, []string{"web"}) ||
		vols[1].Name != "spare" || vols[1].Project != "shop" || len(vols[1].Containers) != 0 {
		t.Errorf("volumes: %+v", vols)
	}
	nets := d.Networks()
	if len(nets) < 2 || nets[0].Name != "net" || nets[0].Builtin || nets[0].Project != "shop" || !reflect.DeepEqual(nets[0].Containers, []string{"web"}) || !nets[len(nets)-1].Builtin {
		t.Errorf("networks: %+v", nets)
	}

	// What a container uses stays.
	if err := d.RemoveVolume("data"); code(err) != 409 {
		t.Error("removing a volume in use:", err)
	}
	if _, err := d.RemoveImage(used.ID, false); code(err) != 409 {
		t.Error("removing an image in use:", err)
	}
	if err := d.RemoveNetwork("bridge"); code(err) != 403 {
		t.Error("removing a pre-defined network:", err)
	}
	if _, err := d.RemoveImage("nothing", false); code(err) != 404 {
		t.Error("removing an unknown image:", err)
	}
	if err := d.RemoveVolume("nothing"); code(err) != 404 {
		t.Error("removing an unknown volume:", err)
	}

	if err := d.RemoveVolume("spare"); err != nil {
		t.Error(err)
	}
	// A name of several only goes itself; the last one takes the image along.
	if done, err := d.RemoveImage("used:v2", true); err != nil || !reflect.DeepEqual(done, []map[string]string{{"Untagged": "used:v2"}}) {
		t.Error("removing one name:", done, err)
	}
	if done, err := d.RemoveImage("free", false); err != nil || len(done) != 2 || done[1]["Deleted"] != free.ID {
		t.Error("removing the only name:", done, err)
	}
	if done, _, err := d.PruneImages(false); err != nil || !reflect.DeepEqual(done, []map[string]string{{"Deleted": bare.ID}}) {
		t.Error("pruning:", done, err)
	}
	if ims, _ := d.Images(); len(ims) != 1 || ims[0].ID != used.ID || len(ims[0].Names) != 1 {
		t.Errorf("images left: %+v", ims)
	}
	if err := d.Remove(c, false); err != nil {
		t.Fatal(err)
	}
	if done, _, err := d.PruneImages(true); err != nil || len(done) != 2 {
		t.Error("pruning all:", done, err)
	}
	if err := d.RemoveNetwork("net"); err != nil {
		t.Error(err)
	}
	if err := d.RemoveVolume("data"); err != nil {
		t.Error(err)
	}
	if ims, _ := d.Images(); len(ims) != 0 || len(d.Volumes()) != 0 {
		t.Errorf("left: %+v, %+v", ims, d.Volumes())
	}
}
