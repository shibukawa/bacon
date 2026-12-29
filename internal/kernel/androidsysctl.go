package kernel

import (
	"strings"
	"sync"

	. "github.com/shibukawa/bacon/internal/linux"
	"github.com/shibukawa/bacon/internal/vfs"
)

// androidSysctls are the sysctls that Android's init.rc writes, with the
// values of a Linux of today. init stops if it cannot set kptr_restrict;
// the rest only log. They take what is written and do nothing with it.
var androidSysctls = map[string]string{
	"abi.swp":                            "0",
	"kernel.hung_task_check_count":       "4194304",
	"kernel.hung_task_panic":             "0",
	"kernel.hung_task_timeout_secs":      "120",
	"kernel.hung_task_warnings":          "10",
	"kernel.kptr_restrict":               "0",
	"kernel.modprobe":                    "/sbin/modprobe",
	"kernel.panic_on_oops":               "0",
	"kernel.perf_cpu_time_max_percent":   "25",
	"kernel.perf_event_max_sample_rate":  "100000",
	"kernel.perf_event_mlock_kb":         "516",
	"kernel.perf_event_paranoid":         "2",
	"kernel.randomize_va_space":          "2",
	"kernel.sched_child_runs_first":      "0",
	"kernel.sched_latency_ns":            "6000000",
	"kernel.sched_schedstats":            "0",
	"kernel.sched_tunable_scaling":       "1",
	"kernel.sched_wakeup_granularity_ns": "1000000",
	"kernel.sysrq":                       "0",
	"kernel.unprivileged_bpf_disabled":   "2", // bpfloader writes it
	"net.core.bpf_jit_enable":            "1",
	"net.core.bpf_jit_harden":            "0",
	"net.core.bpf_jit_kallsyms":          "0",
	"net.core.bpf_jit_limit":             "264241152",
	"net.core.rmem_max":                  "212992",
	"net.core.wmem_max":                  "212992",
	"net.core.xfrm_acq_expires":          "30",
	"net.ipv4.conf.all.accept_redirects": "1",
	"net.ipv4.fwmark_reflect":            "0",
	"net.ipv4.ping_group_range":          "1\t0",
	"net.ipv4.tcp_default_init_rwnd":     "0",
	"net.ipv4.tcp_fwmark_accept":         "0",
	"net.ipv6.conf.all.accept_redirects": "1",
	"net.ipv6.fwmark_reflect":            "0",
	"net.unix.max_dgram_qlen":            "512",
	"vm.dirty_background_ratio":          "10",
	"vm.dirty_expire_centisecs":          "3000",
	"vm.drop_caches":                     "0",
	"vm.min_free_order_shift":            "1",
	"vm.mmap_min_addr":                   "65536",
	"vm.mmap_rnd_bits":                   "33", // init stops unless it can set these
	"vm.mmap_rnd_compat_bits":            "16",
	"vm.overcommit_memory":               "1",
	"vm.page-cluster":                    "3",
	"vm.watermark_boost_factor":          "15000",
}

// Per interface (net.ipv4.conf.IF, net.ipv6.conf.IF and their neigh), with
// Linux's defaults: netd and IpClient set them for each interface they
// bring up, and give it up if they cannot.
var ipv4Conf = map[string]string{
	"accept_local": "0", "accept_redirects": "1", "arp_accept": "0", "arp_announce": "0",
	"arp_ignore": "0", "arp_notify": "0", "bootp_relay": "0", "disable_policy": "0",
	"disable_xfrm": "0", "drop_gratuitous_arp": "0", "drop_unicast_in_l2_multicast": "0",
	"forwarding": "0", "ignore_routes_with_linkdown": "0", "log_martians": "0",
	"mc_forwarding": "0", "promote_secondaries": "0", "proxy_arp": "0", "route_localnet": "0",
	"rp_filter": "0", "secure_redirects": "1", "send_redirects": "1", "shared_media": "1",
	"src_valid_mark": "0",
}

var ipv6Conf = map[string]string{
	"accept_dad": "1", "accept_ra": "1", "accept_ra_defrtr": "1", "accept_ra_min_hop_limit": "1",
	"accept_ra_mtu": "1", "accept_ra_pinfo": "1", "accept_ra_rt_info_max_plen": "0",
	"accept_ra_rt_info_min_plen": "0", "accept_redirects": "1", "accept_source_route": "0",
	"addr_gen_mode": "0", "autoconf": "1", "dad_transmits": "1", "disable_ipv6": "0",
	"enhanced_dad": "1", "forwarding": "0", "hop_limit": "64", "keep_addr_on_down": "0",
	"max_addresses": "16", "max_desync_factor": "600", "mtu": "1500", "ndisc_notify": "0",
	"optimistic_dad": "0", "proxy_ndp": "0", "regen_max_retry": "3",
	"router_solicitation_delay": "1", "router_solicitation_interval": "4",
	"router_solicitation_max_interval": "3600", "router_solicitations": "-1",
	"stable_secret": "", "temp_prefered_lft": "86400", "temp_valid_lft": "604800",
	"use_oif_addrs_only": "0", "use_optimistic": "0", "use_tempaddr": "0",
}

var neighConf = map[string]string{
	"anycast_delay": "100", "app_solicit": "0", "base_reachable_time_ms": "30000",
	"delay_first_probe_time": "5", "gc_stale_time": "60", "locktime": "100",
	"mcast_resolicit": "0", "mcast_solicit": "3", "proxy_delay": "80", "proxy_qlen": "64",
	"retrans_time_ms": "1000", "ucast_solicit": "3", "unres_qlen": "101",
	"unres_qlen_bytes": "212992",
}

// netSysctls are the sysctls of the interfaces ifs (and all, default).
func netSysctls(ifs []string) map[string]string {
	m := map[string]string{}
	for _, i := range append([]string{"all", "default"}, ifs...) {
		for k, v := range ipv4Conf {
			m["net.ipv4.conf."+i+"."+k] = v
		}
		for k, v := range ipv6Conf {
			m["net.ipv6.conf."+i+"."+k] = v
		}
		if i != "all" {
			for k, v := range neighConf {
				m["net.ipv4.neigh."+i+"."+k] = v
				m["net.ipv6.neigh."+i+"."+k] = v
			}
		}
	}
	m["net.ipv4.ip_forward"] = "0"
	m["net.ipv4.ip_local_port_range"] = "32768\t60999"
	m["net.ipv6.ip6frag_time"] = "60"
	return m
}

// sysctlStore holds sysctls that may be written, by name.
type sysctlStore struct {
	mu   sync.Mutex
	vals map[string]string
}

func newSysctlStore(vals map[string]string) *sysctlStore {
	s := &sysctlStore{vals: map[string]string{}}
	for n, v := range vals {
		s.vals[n] = v
	}
	return s
}

// get is the value of a sysctl, "" if it has none.
func (s *sysctlStore) get(name string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vals[name]
}

func (s *sysctlStore) has(name string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.vals[name]
	return ok
}

// node is the file of a sysctl: it reads the value, a write replaces it.
func (s *sysctlStore) node(name string) *vfs.Inode {
	n := vfs.NewInode(procFS, S_IFREG|0o644)
	n.Dev = selinuxOpener(func() FileOps {
		return &textFile{get: func() string {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.vals[name] + "\n"
		}, set: func(v string) error {
			s.mu.Lock()
			s.vals[name] = strings.TrimSpace(v)
			s.mu.Unlock()
			return nil
		}}
	})
	return n
}

// pressureDir is /proc/pressure (PSI), which Android's lmkd watches for
// memory pressure: there is none. A trigger written to a file is taken; the
// file never reports that it fired.
func pressureDir() *vfs.Inode {
	const none = "some avg10=0.00 avg60=0.00 avg300=0.00 total=0\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n"
	return dirNode(func() map[string]*vfs.Inode {
		m := map[string]*vfs.Inode{}
		for _, name := range []string{"memory", "cpu", "io", "irq"} {
			n := vfs.NewInode(procFS, S_IFREG|0o666)
			n.Dev = selinuxOpener(func() FileOps {
				return &psiFile{textFile{get: func() string { return none }, set: func(string) error { return nil }}}
			})
			m[name] = n
		}
		return m
	})
}

// psiFile is a pressure file: readable, and never ready for POLLPRI.
type psiFile struct{ textFile }

func (p *psiFile) Readiness(mask uint32) uint32 { return mask & (POLLIN | POLLOUT) }
