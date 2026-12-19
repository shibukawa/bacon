package api

import "github.com/shibukawa/bacon/internal/image"

type ContainerConfig struct {
	Hostname     string              `json:"Hostname"`
	Domainname   string              `json:"Domainname"`
	User         string              `json:"User"`
	AttachStdin  bool                `json:"AttachStdin"`
	AttachStdout bool                `json:"AttachStdout"`
	AttachStderr bool                `json:"AttachStderr"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts,omitempty"`
	Tty          bool                `json:"Tty"`
	OpenStdin    bool                `json:"OpenStdin"`
	StdinOnce    bool                `json:"StdinOnce"`
	Env          []string            `json:"Env"`
	Cmd          []string            `json:"Cmd"`
	Image        string              `json:"Image"`
	Volumes      map[string]struct{} `json:"Volumes,omitempty"`
	WorkingDir   string              `json:"WorkingDir"`
	Entrypoint   []string            `json:"Entrypoint"`
	Labels       map[string]string   `json:"Labels"`
	StopSignal   string              `json:"StopSignal,omitempty"`
	StopTimeout  *int                `json:"StopTimeout,omitempty"`
	Healthcheck  *image.HealthConfig `json:"Healthcheck,omitempty"`
}

type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type Mount struct {
	Type     string `json:"Type"`
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly"`

	VolumeOptions *VolumeOptions `json:"VolumeOptions,omitempty"`
	TmpfsOptions  *TmpfsOptions  `json:"TmpfsOptions,omitempty"`
}

type TmpfsOptions struct {
	SizeBytes int64  `json:"SizeBytes,omitempty"`
	Mode      uint32 `json:"Mode,omitempty"` // os.FileMode
}

type VolumeOptions struct {
	// NoCopy keeps a new volume empty instead of filling it with what the
	// image has at the mount point.
	NoCopy bool              `json:"NoCopy,omitempty"`
	Labels map[string]string `json:"Labels,omitempty"`
}

// Ulimit is an initial resource limit of the container's processes.
type Ulimit struct {
	Name string `json:"Name"`
	Soft int64  `json:"Soft"`
	Hard int64  `json:"Hard"`
}

type NetworkingConfig struct {
	EndpointsConfig map[string]*EndpointConfig `json:"EndpointsConfig"`
}

type Device struct {
	PathOnHost        string `json:"PathOnHost"`
	PathInContainer   string `json:"PathInContainer"`
	CgroupPermissions string `json:"CgroupPermissions"`
}

type DeviceRequest struct {
	Driver       string     `json:"Driver"`
	Count        int        `json:"Count"`
	DeviceIDs    []string   `json:"DeviceIDs"`
	Capabilities [][]string `json:"Capabilities"`
}

// wantsGPU reports whether a request is for GPUs: docker run --gpus asks
// for the capability "gpu".
func (r DeviceRequest) wantsGPU() bool {
	for _, caps := range r.Capabilities {
		for _, c := range caps {
			if c == "gpu" {
				return true
			}
		}
	}
	return r.Driver == "nvidia"
}

type HostConfig struct {
	Binds         []string                 `json:"Binds"`
	NetworkMode   string                   `json:"NetworkMode"`
	PortBindings  map[string][]PortBinding `json:"PortBindings"`
	RestartPolicy RestartPolicy            `json:"RestartPolicy"`
	AutoRemove    bool                     `json:"AutoRemove"`
	ExtraHosts    []string                 `json:"ExtraHosts"`
	Links         []string                 `json:"Links,omitempty"`
	Devices       []Device                 `json:"Devices"`
	// DeviceRequests asks for GPUs (docker run --gpus).
	DeviceRequests []DeviceRequest `json:"DeviceRequests,omitempty"`
	Memory         int64           `json:"Memory"`
	Init           *bool           `json:"Init,omitempty"`
	Privileged     bool            `json:"Privileged"`
	CapAdd         []string        `json:"CapAdd"`
	CapDrop        []string        `json:"CapDrop"`
	SecurityOpt    []string        `json:"SecurityOpt"`
	Mounts         []Mount         `json:"Mounts"`
	ConsoleSize    [2]uint         `json:"ConsoleSize"`
	// Tmpfs maps mount points to options (docker run --tmpfs).
	Tmpfs map[string]string `json:"Tmpfs,omitempty"`

	// CPU limits (docker run --cpus, --cpu-quota, --cpu-period,
	// --cpuset-cpus), which the container's cgroup shows.
	NanoCpus        int64             `json:"NanoCpus"`
	CpuQuota        int64             `json:"CpuQuota"`
	CpuPeriod       int64             `json:"CpuPeriod"`
	CpusetCpus      string            `json:"CpusetCpus"`
	PublishAllPorts bool              `json:"PublishAllPorts"`
	ReadonlyRootfs  bool              `json:"ReadonlyRootfs"`
	ShmSize         int64             `json:"ShmSize"`
	Sysctls         map[string]string `json:"Sysctls,omitempty"`
	DNS             []string          `json:"Dns"`
	DNSSearch       []string          `json:"DnsSearch"`
	DNSOptions      []string          `json:"DnsOptions"`
	// VolumesFrom names containers whose mounts this one gets too:
	// CONTAINER[:ro|:rw].
	VolumesFrom []string `json:"VolumesFrom"`
	PidsLimit   *int64   `json:"PidsLimit,omitempty"`
	Ulimits     []Ulimit `json:"Ulimits"`
	GroupAdd    []string `json:"GroupAdd"`
	PidMode     string   `json:"PidMode"`
	IpcMode     string   `json:"IpcMode"`
	UTSMode     string   `json:"UTSMode"`
	UsernsMode  string   `json:"UsernsMode"`
	Runtime     string   `json:"Runtime,omitempty"`
}

type CreateRequest struct {
	ContainerConfig
	HostConfig       HostConfig       `json:"HostConfig"`
	NetworkingConfig NetworkingConfig `json:"NetworkingConfig"`
}

type ExecConfig struct {
	AttachStdin  bool     `json:"AttachStdin"`
	AttachStdout bool     `json:"AttachStdout"`
	AttachStderr bool     `json:"AttachStderr"`
	Tty          bool     `json:"Tty"`
	Env          []string `json:"Env"`
	Cmd          []string `json:"Cmd"`
	WorkingDir   string   `json:"WorkingDir"`
	User         string   `json:"User"`
	Privileged   bool     `json:"Privileged"`
	DetachKeys   string   `json:"DetachKeys"`
	ConsoleSize  *[2]uint `json:"ConsoleSize,omitempty"`
}
