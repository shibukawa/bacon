//go:build amd64 || arm64

package whptest

import "github.com/shibukawa/bacon/internal/kvm"

var kvmOpen = kvm.Open
