package api

import (
	"strings"
	"testing"
)

func TestUpdate(t *testing.T) {
	s := testServer(t, t.TempDir())
	c := addCtr(t, s, "u", HostConfig{}, NetworkingConfig{})
	c.state = "exited"
	path := "/containers/" + c.ID + "/update"
	r := call(t, s, "POST", path, `{"RestartPolicy":{"Name":"on-failure","MaximumRetryCount":3},"Memory":536870912,"NanoCpus":1000000000,"CpuShares":512}`, 200)
	if w := r["Warnings"].([]any); len(w) != 0 {
		t.Errorf("warnings for a stopped container: %v", w)
	}
	hc := call(t, s, "GET", "/containers/"+c.ID+"/json", "", 200)["HostConfig"].(map[string]any)
	if hc["NanoCpus"] != 1e9 || hc["CpuShares"] != 512.0 {
		t.Errorf("inspect: %v", hc)
	}
	if c.Host.RestartPolicy != (RestartPolicy{"on-failure", 3}) || c.Host.Memory != 512<<20 || c.Host.NanoCpus != 1e9 || c.Host.CpuShares != 512 {
		t.Errorf("host config: %+v", c.Host)
	}
	// Zero values leave the settings alone; CPU quota replaces NanoCpus.
	call(t, s, "POST", path, `{"CpuQuota":50000,"CpuPeriod":100000}`, 200)
	if c.Host.Memory != 512<<20 || c.Host.NanoCpus != 0 || c.Host.CpuQuota != 50000 {
		t.Errorf("after the second update: %+v", c.Host)
	}

	c.state = "running"
	r = call(t, s, "POST", path, `{"Memory":1073741824,"PidsLimit":100,"Ulimits":[{"Name":"nofile","Soft":10,"Hard":10}]}`, 200)
	w := r["Warnings"].([]any)
	if len(w) != 2 || !strings.Contains(w[0].(string), "started again") || !strings.Contains(w[1].(string), "Ulimits") {
		t.Errorf("warnings: %v", w)
	}
	if c.Host.PidsLimit == nil || *c.Host.PidsLimit != 100 {
		t.Errorf("PidsLimit: %v", c.Host.PidsLimit)
	}
	// Only a new memory limit waits for the next start.
	r = call(t, s, "POST", path, `{"NanoCpus":500000000,"PidsLimit":-1}`, 200)
	if w := r["Warnings"].([]any); len(w) != 0 {
		t.Errorf("warnings for CPU limits: %v", w)
	}
	if *c.Host.PidsLimit != 0 {
		t.Errorf("PidsLimit -1: %v", *c.Host.PidsLimit)
	}
	call(t, s, "POST", path, `{"CpusetCpus":"999"}`, 400)
	call(t, s, "POST", path, `{"RestartPolicy":{"Name":"sometimes"}}`, 400)
	call(t, s, "POST", path, `{"Memory":1024}`, 400)
	call(t, s, "POST", path, `{"NanoCpus":1000000000,"CpuQuota":1}`, 400)
	c.Host.AutoRemove = true
	call(t, s, "POST", path, `{"RestartPolicy":{"Name":"always"}}`, 400)
}

func TestApplyChanges(t *testing.T) {
	cfg := map[string]any{"Cmd": []any{"old"}, "Env": []any{"PATH=/bin"}, "Shell": []any{"/bin/bash", "-c"}}
	err := applyChanges(cfg, []string{
		"ENTRYPOINT run me", "ENV X=$PATH:/x", "LABEL a=b", "VOLUME /data", "USER 1000", "WORKDIR /srv", "WORKDIR sub",
		"STOPSIGNAL SIGINT", "ONBUILD RUN true", "HEALTHCHECK CMD true", "EXPOSE 53/udp",
	})
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"Entrypoint": `["/bin/bash","-c","run me"]`, "Cmd": "null", "Env": `["X=/bin:/x","PATH=/bin"]`, "Labels": `{"a":"b"}`,
		"Volumes": `{"/data":{}}`, "User": `"1000"`, "WorkingDir": `"/srv/sub"`, "StopSignal": `"SIGINT"`, "OnBuild": `["RUN true"]`,
		"ExposedPorts": `{"53/udp":{}}`,
	} {
		if got := mustJSON(cfg[k]); got != want {
			t.Errorf("%s = %s, want %s", k, got, want)
		}
	}
	if cfg["Healthcheck"] == nil {
		t.Error("no health check")
	}
	if err := applyChanges(cfg, []string{"COPY a b"}); err == nil || !strings.Contains(err.Error(), "not a valid change command") {
		t.Errorf("COPY: %v", err)
	}
}
