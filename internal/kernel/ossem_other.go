//go:build !(darwin && arm64)

package kernel

const haveOSSem = false

type osSem uintptr

func newOSSem() osSem    { return 0 }
func (s osSem) wait()    {}
func (s osSem) signal()  {}
func (s osSem) release() {}
