package androidimg

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/shibukawa/bacon/internal/androidfs"
)

// expand writes the file of the zip whose name ends with name into dir (once:
// a copy of the right size is kept), and opens it. The images in Google's
// and AOSP's zips are deflated, so they cannot be read where they are.
func expand(z *zip.Reader, dir, name string, progress func(string, int64, int64)) (*os.File, error) {
	var zf *zip.File
	for _, f := range z.File {
		if f.Name == name || strings.HasSuffix(f.Name, "/"+name) {
			zf = f
		}
	}
	if zf == nil {
		return nil, fmt.Errorf("%s: not in the zip", name)
	}
	out := filepath.Join(dir, path.Base(name))
	if st, err := os.Stat(out); err == nil && st.Size() == int64(zf.UncompressedSize64) {
		return os.Open(out)
	}
	r, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	tmp := out + ".part"
	w, err := os.Create(tmp)
	if err != nil {
		return nil, err
	}
	total := int64(zf.UncompressedSize64)
	var done int64
	buf := make([]byte, 4<<20)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				w.Close()
				return nil, werr
			}
			done += int64(n)
			if progress != nil {
				progress(name, done, total)
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			w.Close()
			return nil, fmt.Errorf("%s: %w", name, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, out); err != nil {
		return nil, err
	}
	return os.Open(out)
}

func partition(parts []androidfs.Partition, name string) (androidfs.Partition, error) {
	for _, p := range parts {
		if p.Name == name {
			return p, nil
		}
	}
	return androidfs.Partition{}, fmt.Errorf("no partition %s", name)
}

func openFS(parts []androidfs.Partition, name string) (androidfs.FS, error) {
	p, err := partition(parts, name)
	if err != nil {
		return nil, err
	}
	f, err := androidfs.Open(p)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return f, nil
}

// Opened are the files that Open keeps open.
type Opened struct{ files []*os.File }

// Close closes them.
func (o *Opened) Close() error {
	for _, f := range o.files {
		f.Close()
	}
	return nil
}

// OpenSources opens the SDK's system image zip (sdkZip) and Cuttlefish's
// image zip (cfZip), expanding the images bacon reads into work. Without
// cfZip ("": Android 17) the SDK's vendor is the image's too.
func OpenSources(sdkZip, cfZip, work string, progress func(string, int64, int64)) (*Sources, *Opened, error) {
	o := &Opened{}
	s, err := openSources(o, sdkZip, cfZip, work, progress)
	if err != nil {
		o.Close()
		return nil, nil, err
	}
	return s, o, nil
}

func openSources(o *Opened, sdkZip, cfZip, work string, progress func(string, int64, int64)) (*Sources, error) {
	if err := os.MkdirAll(work, 0o755); err != nil {
		return nil, err
	}
	s := &Sources{}
	sdk, err := zip.OpenReader(sdkZip)
	if err != nil {
		return nil, err
	}
	defer sdk.Close()
	// system.img is a GPT disk whose partition super holds system,
	// system_ext and product; vendor.img a GPT disk with vendor.
	sys, err := expand(&sdk.Reader, work, "system.img", progress)
	if err != nil {
		return nil, err
	}
	o.files = append(o.files, sys)
	disk, err := androidfs.GPT(sys)
	if err != nil {
		return nil, fmt.Errorf("system.img: %w", err)
	}
	super, err := partition(disk, "super")
	if err != nil {
		return nil, fmt.Errorf("system.img: %w", err)
	}
	parts, err := androidfs.Super(super)
	if err != nil {
		return nil, fmt.Errorf("system.img: %w", err)
	}
	if s.System, err = openFS(parts, "system"); err != nil {
		return nil, err
	}
	if s.SystemExt, err = openFS(parts, "system_ext"); err != nil {
		return nil, err
	}
	if s.Product, err = openFS(parts, "product"); err != nil {
		return nil, err
	}
	ven, err := expand(&sdk.Reader, work, "vendor.img", progress)
	if err != nil {
		return nil, err
	}
	o.files = append(o.files, ven)
	vdisk, err := androidfs.GPT(ven)
	if err != nil {
		return nil, fmt.Errorf("vendor.img: %w", err)
	}
	if s.SDKVendor, err = openFS(vdisk, "vendor"); err != nil {
		return nil, err
	}
	if cfZip == "" {
		s.Vendor = s.SDKVendor
		return s, nil
	}

	cf, err := zip.OpenReader(cfZip)
	if err != nil {
		return nil, err
	}
	defer cf.Close()
	// Cuttlefish's super.img is sparse, its partitions EROFS (slot a).
	sf, err := expand(&cf.Reader, work, "super.img", progress)
	if err != nil {
		return nil, err
	}
	o.files = append(o.files, sf)
	var sr io.ReaderAt = sf
	if androidfs.IsSparse(sf) {
		if sr, err = androidfs.OpenSparse(sf); err != nil {
			return nil, err
		}
	}
	cparts, err := androidfs.Super(sr)
	if err != nil {
		return nil, fmt.Errorf("super.img: %w", err)
	}
	if s.Vendor, err = openFS(cparts, "vendor_a"); err != nil {
		return nil, err
	}
	if s.ODM, err = openFS(cparts, "odm_a"); err != nil {
		return nil, err
	}
	vb, err := expand(&cf.Reader, work, "vendor_boot.img", progress)
	if err != nil {
		return nil, err
	}
	o.files = append(o.files, vb)
	boot, err := androidfs.ReadVendorBoot(vb)
	if err != nil {
		return nil, err
	}
	s.VendorBootconfig = boot.Bootconfig
	return s, nil
}
