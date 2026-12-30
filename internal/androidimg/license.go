package androidimg

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
)

// SDKRepository lists the SDK's system images with Google APIs, and the
// licenses that come with them: what sdkmanager shows before it downloads
// one. The license of an image depends on its ABI (arm64-v8a's is
// android-sdk-arm-dbt-license, x86_64's android-sdk-license). The images
// with Google Play have a list of their own beside it (repositoryOf).
const SDKRepository = "https://dl.google.com/android/repository/sys-img/google_apis/sys-img2-4.xml"

// repositoryOf is the list of the SDK's repository that has the image d:
// the one in its directory.
func repositoryOf(d Download) string {
	u := strings.SplitN(d.URL, "?", 2)[0]
	if i := strings.LastIndex(u, "/"); i >= 0 && strings.Contains(u, "/sys-img/") {
		return u[:i+1] + path.Base(SDKRepository)
	}
	return SDKRepository
}

// License is a license of the SDK: its ID and its text.
type License struct {
	ID, Text string
}

// Sum is the SHA-256 of the text: an agreement to one text is not one to the
// next (sdkmanager keeps them so too).
func (l License) Sum() string {
	s := sha256.Sum256([]byte(l.Text))
	return hex.EncodeToString(s[:])
}

// LicenseOf returns the license of the system image d, as the SDK's
// repository says.
func LicenseOf(ctx context.Context, d Download) (License, error) {
	repo := repositoryOf(d)
	req, err := http.NewRequestWithContext(ctx, "GET", repo, nil)
	if err != nil {
		return License{}, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return License{}, fmt.Errorf("the SDK's licenses: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return License{}, fmt.Errorf("the SDK's licenses: %s: %s", repo, res.Status)
	}
	return licenseIn(io.LimitReader(res.Body, 16<<20), path.Base(strings.SplitN(d.URL, "?", 2)[0]))
}

// sdkRepository is the part of the repository's XML that names licenses.
type sdkRepository struct {
	Licenses []struct {
		ID   string `xml:"id,attr"`
		Text string `xml:",chardata"`
	} `xml:"license"`
	Packages []struct {
		Path    string `xml:"path,attr"`
		License struct {
			Ref string `xml:"ref,attr"`
		} `xml:"uses-license"`
		URLs []string `xml:"archives>archive>complete>url"`
	} `xml:"remotePackage"`
}

// licenseIn finds the license of the package whose archive is file.
func licenseIn(r io.Reader, file string) (License, error) {
	var repo sdkRepository
	if err := xml.NewDecoder(r).Decode(&repo); err != nil {
		return License{}, fmt.Errorf("the SDK's licenses: %w", err)
	}
	for _, p := range repo.Packages {
		for _, u := range p.URLs {
			if path.Base(u) != file {
				continue
			}
			for _, l := range repo.Licenses {
				if l.ID == p.License.Ref {
					return License{ID: l.ID, Text: strings.TrimSpace(l.Text)}, nil
				}
			}
			return License{}, fmt.Errorf("the SDK's repository names no license %q for %s", p.License.Ref, p.Path)
		}
	}
	return License{}, fmt.Errorf("the SDK's repository has no %s", file)
}
