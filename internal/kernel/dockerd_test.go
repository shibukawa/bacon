package kernel

import (
	"errors"
	"reflect"
	"testing"
)

func TestParseDockerd(t *testing.T) {
	files := map[string]string{
		"/h.json":   `{"hosts": ["unix:///a"], "tlsverify": true, "tlscert": "/c", "group": ""}`,
		"/bad.json": `{`,
		"/e.json":   " \n",
	}
	read := func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, errors.New("no such file")
	}
	def := []string{"unix:///var/run/docker.sock"}
	for _, x := range []struct {
		args   []string
		hosts  []string
		tls    bool
		verify bool
		fails  bool
	}{
		{nil, def, false, false, false},
		{[]string{"--containerd", "/run/containerd.sock", "--dns", "1.1.1.1", "--debug"}, def, false, false, false},
		{[]string{"-H", "unix:///x", "--host=tcp://0.0.0.0:2376", "-Htcp://:1", "-H=tcp://:2"}, []string{"unix:///x", "tcp://0.0.0.0:2376", "tcp://:1", "tcp://:2"}, false, false, false},
		{[]string{"--tls=false"}, def, false, false, false},
		{[]string{"--tls"}, def, true, false, false},
		{[]string{"--tlsverify"}, def, true, true, false},
		{[]string{"--config-file", "/h.json"}, []string{"unix:///a"}, true, true, false},
		{[]string{"--config-file=/e.json"}, def, false, false, false},
		{[]string{"--config-file=/h.json", "-H", "unix:///x"}, nil, false, false, true},
		{[]string{"--config-file=/bad.json"}, nil, false, false, true},
		{[]string{"--config-file=/none"}, nil, false, false, true},
		{[]string{"-H"}, nil, false, false, true},
	} {
		o, err := parseDockerd(x.args, read)
		if (err != nil) != x.fails {
			t.Errorf("%q: %v", x.args, err)
		}
		if err == nil && (!reflect.DeepEqual(o.hosts, x.hosts) || o.tls != x.tls || o.verify != x.verify) {
			t.Errorf("%q: %+v", x.args, o)
		}
	}
	if o, _ := parseDockerd([]string{"--config-file=/h.json"}, read); o.crt != "/c" || o.group != "" {
		t.Errorf("%+v", o)
	}
}
