package virgl

// The release of bacon-contrib whose virglrenderer the installers carry
// (https://github.com/shibukawa/bacon-contrib/tree/main/virglrenderer):
// Venus only, its render server and, on macOS, MoltenVK as libvulkan.dylib.
// tools/package fetches it and checks it against these hashes, from the
// release's SHA256SUMS.
const Release = "virglrenderer-1.3.0-2"

// ReleaseURL is where the files of Release are.
const ReleaseURL = "https://github.com/shibukawa/bacon-contrib/releases/download/" + Release + "/"

// ReleaseFile is a file of Release.
type ReleaseFile struct {
	File   string
	SHA256 string
}

// ReleaseFiles are the archives of Release by GOOS/GOARCH.
var ReleaseFiles = map[string]ReleaseFile{
	"darwin/arm64":  {Release + "-macos-arm64.tar.gz", "ac7c16fce21900c4f7d123f063e212094373bdacb63c4ddfc3ab77c5a59cd46f"},
	"windows/arm64": {Release + "-windows-arm64.zip", "ed97fd387a508837e9def7ecec155c9a0b52cff3d52c2f1f6ca545629ad679b8"},
	"windows/amd64": {Release + "-windows-x64.zip", "417d215ed419f18b2d689aa8800fe3ad5603e2286eba3c82df866d05099d518d"},
}
