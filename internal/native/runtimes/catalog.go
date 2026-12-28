package runtimes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const maxMetadataSize = 32 << 20

// Line is one version line that can be installed.
type Line struct {
	Name string `json:"name"`
	// Version is the newest build of the line.
	Version string `json:"version"`
	URL     string `json:"url"`
	// Checksum is a hexadecimal SHA-256 or SHA-512 published by the source.
	Checksum string `json:"checksum"`
	LTS      bool   `json:"lts,omitempty"`
	// Ended means that the source no longer publishes fixes for the line.
	Ended bool `json:"ended,omitempty"`
	// EndsOn is the last day with fixes as YYYY-MM-DD, when the source names it.
	EndsOn string `json:"ends_on,omitempty"`
}

// catalog reads the release information of each runtime's official source.
type catalog struct {
	client *http.Client
	// architecture is "amd64" or "arm64".
	architecture string
	// avx2 selects Bun's regular x86-64 build. Older processors need another.
	avx2 bool
}

// downloadHosts are the only servers contacted for release information and
// archives, including after redirects.
var downloadHosts = map[string]bool{
	"go.dev":                               true,
	"dl.google.com":                        true,
	"builds.dotnet.microsoft.com":          true,
	"api.adoptium.net":                     true,
	"peps.python.org":                      true,
	"api.github.com":                       true,
	"github.com":                           true,
	"objects.githubusercontent.com":        true,
	"release-assets.githubusercontent.com": true,
}

func validateURL(target *url.URL) error {
	if target.Scheme != "https" || target.User != nil || !downloadHosts[target.Host] {
		return fmt.Errorf("the address %q is not an official download source", target.Redacted())
	}
	return nil
}

func newClient() *http.Client {
	return &http.Client{CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return validateURL(request.URL)
	}}
}

func (c catalog) open(ctx context.Context, address string) (io.ReadCloser, error) {
	target, err := url.Parse(address)
	if err != nil {
		return nil, errors.New("invalid download address")
	}
	if err := validateURL(target); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "redlaunch-native")
	response, err := c.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, fmt.Errorf("%s answered %s", target.Host, response.Status)
	}
	return response.Body, nil
}

func (c catalog) read(ctx context.Context, address string) ([]byte, error) {
	body, err := c.open(ctx, address)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	contents, err := io.ReadAll(io.LimitReader(body, maxMetadataSize+1))
	if err != nil {
		return nil, err
	}
	if len(contents) > maxMetadataSize {
		return nil, errors.New("the release information is too large")
	}
	return contents, nil
}

func (c catalog) decode(ctx context.Context, address string, target any) error {
	contents, err := c.read(ctx, address)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(contents, target); err != nil {
		return errors.New("the release information could not be read")
	}
	return nil
}

// lines returns the available version lines of a runtime, newest first.
func (c catalog) lines(ctx context.Context, runtime string) ([]Line, error) {
	var lines []Line
	var err error
	switch runtime {
	case "go":
		lines, err = c.goLines(ctx)
	case "bun":
		lines, err = c.bunLines(ctx)
	case "dotnet":
		lines, err = c.dotnetLines(ctx)
	case "jdk":
		lines, err = c.jdkLines(ctx)
	case "python":
		lines, err = c.pythonLines(ctx)
	default:
		return nil, ErrUnknown
	}
	if err != nil {
		return nil, err
	}
	if len(lines) == 0 {
		return nil, errors.New("the source lists no release for this server")
	}
	for _, line := range lines {
		if err := line.validate(); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(lines, func(a, b Line) int { return compareVersions(b.Name, a.Name) })
	return lines, nil
}

var (
	linePattern     = regexp.MustCompile(`^[0-9]{1,4}(\.[0-9]{1,4})?$`)
	versionPattern  = regexp.MustCompile(`^[0-9]{1,9}(\.[0-9]{1,9}){0,5}(\+[0-9]{1,9})?$`)
	checksumPattern = regexp.MustCompile(`^([0-9a-f]{64}|[0-9a-f]{128})$`)
	datePattern     = regexp.MustCompile(`^([0-9]{4}-[0-9]{2}-[0-9]{2})?$`)
)

// validate rejects values that would be unsafe as a path or cannot be verified.
func (l Line) validate() error {
	target, err := url.Parse(l.URL)
	if err != nil {
		return errors.New("the release information contains an invalid address")
	}
	if err := validateURL(target); err != nil {
		return err
	}
	if !linePattern.MatchString(l.Name) || !versionPattern.MatchString(l.Version) ||
		!checksumPattern.MatchString(l.Checksum) || !datePattern.MatchString(l.EndsOn) {
		return errors.New("the release information contains an unexpected value")
	}
	if !strings.HasSuffix(target.Path, ".zip") && !strings.HasSuffix(target.Path, ".tar.gz") {
		return errors.New("the release has an unexpected archive type")
	}
	return nil
}

// goLines reads go.dev, which lists only the releases that still get fixes.
func (c catalog) goLines(ctx context.Context) ([]Line, error) {
	var releases []struct {
		Version string `json:"version"`
		Stable  bool   `json:"stable"`
		Files   []struct {
			Filename string `json:"filename"`
			OS       string `json:"os"`
			Arch     string `json:"arch"`
			Kind     string `json:"kind"`
			SHA256   string `json:"sha256"`
		} `json:"files"`
	}
	if err := c.decode(ctx, "https://go.dev/dl/?mode=json", &releases); err != nil {
		return nil, err
	}
	var lines []Line
	for _, release := range releases {
		version := strings.TrimPrefix(release.Version, "go")
		if !release.Stable {
			continue
		}
		for _, file := range release.Files {
			if file.OS == "linux" && file.Arch == c.architecture && file.Kind == "archive" {
				lines = append(lines, Line{Name: minor(version), Version: version, Checksum: file.SHA256,
					URL: "https://go.dev/dl/" + url.PathEscape(file.Filename)})
			}
		}
	}
	return lines, nil
}

type githubRelease struct {
	TagName    string `json:"tag_name"`
	Draft      bool   `json:"draft"`
	Prerelease bool   `json:"prerelease"`
	Assets     []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func (r githubRelease) asset(name string) string {
	for _, asset := range r.Assets {
		if asset.Name == name {
			return asset.URL
		}
	}
	return ""
}

// checksums reads a file with "checksum  name" lines from a release.
func (c catalog) checksums(ctx context.Context, release githubRelease, name string) (map[string]string, error) {
	contents, err := c.read(ctx, release.asset(name))
	if err != nil {
		return nil, fmt.Errorf("read checksums: %w", err)
	}
	result := map[string]string{}
	for line := range strings.Lines(string(contents)) {
		if fields := strings.Fields(line); len(fields) == 2 {
			result[strings.TrimPrefix(fields[1], "*")] = fields[0]
		}
	}
	return result, nil
}

// bunLines offers the two newest lines. Bun publishes no support dates, and
// fixes appear only in the newest line.
func (c catalog) bunLines(ctx context.Context) ([]Line, error) {
	var releases []githubRelease
	if err := c.decode(ctx, "https://api.github.com/repos/oven-sh/bun/releases?per_page=30", &releases); err != nil {
		return nil, err
	}
	newest := map[string]githubRelease{}
	for _, release := range releases {
		version := strings.TrimPrefix(release.TagName, "bun-v")
		if release.Draft || release.Prerelease || version == release.TagName || !versionPattern.MatchString(version) {
			continue
		}
		known, exists := newest[minor(version)]
		if !exists || compareVersions(version, strings.TrimPrefix(known.TagName, "bun-v")) > 0 {
			newest[minor(version)] = release
		}
	}
	names := make([]string, 0, len(newest))
	for name := range newest {
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int { return compareVersions(b, a) })
	file := map[string]string{"amd64": "bun-linux-x64.zip", "arm64": "bun-linux-aarch64.zip"}[c.architecture]
	if c.architecture == "amd64" && !c.avx2 {
		file = "bun-linux-x64-baseline.zip"
	}
	var lines []Line
	for i, name := range names[:min(len(names), 2)] {
		release := newest[name]
		checksums, err := c.checksums(ctx, release, "SHASUMS256.txt")
		if err != nil {
			return nil, err
		}
		lines = append(lines, Line{Name: name, Version: strings.TrimPrefix(release.TagName, "bun-v"),
			URL: release.asset(file), Checksum: checksums[file], Ended: i > 0})
	}
	return lines, nil
}

const dotnetMetadata = "https://builds.dotnet.microsoft.com/dotnet/release-metadata/"

func (c catalog) dotnetLines(ctx context.Context) ([]Line, error) {
	var index struct {
		Channels []struct {
			Channel string `json:"channel-version"`
			SDK     string `json:"latest-sdk"`
			Phase   string `json:"support-phase"`
			Type    string `json:"release-type"`
			EndsOn  string `json:"eol-date"`
		} `json:"releases-index"`
	}
	if err := c.decode(ctx, dotnetMetadata+"releases-index.json", &index); err != nil {
		return nil, err
	}
	platform := map[string]string{"amd64": "linux-x64", "arm64": "linux-arm64"}[c.architecture]
	var lines []Line
	for _, channel := range index.Channels {
		if (channel.Phase != "active" && channel.Phase != "maintenance") || !linePattern.MatchString(channel.Channel) {
			continue
		}
		var details struct {
			Releases []struct {
				SDKs []struct {
					Version string `json:"version"`
					Files   []struct {
						Name     string `json:"name"`
						Platform string `json:"rid"`
						URL      string `json:"url"`
						Hash     string `json:"hash"`
					} `json:"files"`
				} `json:"sdks"`
			} `json:"releases"`
		}
		if err := c.decode(ctx, dotnetMetadata+channel.Channel+"/releases.json", &details); err != nil {
			return nil, err
		}
		found := false
		for _, release := range details.Releases {
			for _, sdk := range release.SDKs {
				for _, file := range sdk.Files {
					if !found && sdk.Version == channel.SDK && file.Platform == platform && file.Name == "dotnet-sdk-"+platform+".tar.gz" {
						found = true
						lines = append(lines, Line{Name: channel.Channel, Version: sdk.Version, URL: file.URL,
							Checksum: strings.ToLower(file.Hash), LTS: channel.Type == "lts", EndsOn: channel.EndsOn})
					}
				}
			}
		}
	}
	return lines, nil
}

// jdkLines offers the long-term releases and the newest release. Adoptium stops
// updating other releases when their successor appears.
func (c catalog) jdkLines(ctx context.Context) ([]Line, error) {
	var info struct {
		LTS    []int `json:"available_lts_releases"`
		Newest int   `json:"most_recent_feature_release"`
	}
	if err := c.decode(ctx, "https://api.adoptium.net/v3/info/available_releases", &info); err != nil {
		return nil, err
	}
	majors := []int{info.Newest}
	for _, major := range info.LTS {
		if major >= 11 && major != info.Newest {
			majors = append(majors, major)
		}
	}
	architecture := map[string]string{"amd64": "x64", "arm64": "aarch64"}[c.architecture]
	var lines []Line
	for _, major := range majors {
		var assets []struct {
			Name   string `json:"release_name"`
			Binary struct {
				Package struct {
					URL      string `json:"link"`
					Checksum string `json:"checksum"`
				} `json:"package"`
			} `json:"binary"`
		}
		address := fmt.Sprintf("https://api.adoptium.net/v3/assets/latest/%d/hotspot?architecture=%s&image_type=jdk&os=linux&vendor=eclipse", major, architecture)
		if err := c.decode(ctx, address, &assets); err != nil {
			return nil, err
		}
		if len(assets) == 0 {
			continue
		}
		lines = append(lines, Line{Name: strconv.Itoa(major), Version: strings.TrimPrefix(assets[0].Name, "jdk-"),
			URL: assets[0].Binary.Package.URL, Checksum: assets[0].Binary.Package.Checksum, LTS: slices.Contains(info.LTS, major)})
	}
	return lines, nil
}

var pythonAsset = regexp.MustCompile(`^cpython-([0-9]+\.[0-9]+\.[0-9]+)\+([0-9]{8})-(x86_64|aarch64)-unknown-linux-gnu-install_only_stripped\.tar\.gz$`)

// pythonLines combines the builds of python-build-standalone with Python's own
// support dates. The build date is part of the version, because the same Python
// release is rebuilt when a bundled library gets a fix.
func (c catalog) pythonLines(ctx context.Context) ([]Line, error) {
	var release githubRelease
	if err := c.decode(ctx, "https://api.github.com/repos/astral-sh/python-build-standalone/releases/latest", &release); err != nil {
		return nil, err
	}
	var cycle map[string]struct {
		Status string `json:"status"`
		EndsOn string `json:"end_of_life"`
	}
	if err := c.decode(ctx, "https://peps.python.org/api/release-cycle.json", &cycle); err != nil {
		return nil, err
	}
	checksums, err := c.checksums(ctx, release, "SHA256SUMS")
	if err != nil {
		return nil, err
	}
	architecture := map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[c.architecture]
	var lines []Line
	for _, asset := range release.Assets {
		match := pythonAsset.FindStringSubmatch(asset.Name)
		if match == nil || match[3] != architecture {
			continue
		}
		name := minor(match[1])
		support, known := cycle[name]
		if !known || (support.Status != "bugfix" && support.Status != "security") {
			continue
		}
		lines = append(lines, Line{Name: name, Version: match[1] + "+" + match[2], URL: asset.URL,
			Checksum: checksums[asset.Name], EndsOn: endOfMonth(support.EndsOn)})
	}
	return lines, nil
}

// endOfMonth completes a date given as YYYY-MM.
func endOfMonth(date string) string {
	month, err := time.Parse("2006-01", date)
	if err != nil {
		return date
	}
	return month.AddDate(0, 1, -1).Format(time.DateOnly)
}

// minor returns the first two components of a version.
func minor(version string) string {
	parts := strings.SplitN(version, ".", 3)
	return strings.Join(parts[:min(len(parts), 2)], ".")
}

// compareVersions compares dotted numbers, then the build number after a plus
// sign. Missing components count as zero.
func compareVersions(a, b string) int {
	aVersion, aBuild, _ := strings.Cut(a, "+")
	bVersion, bBuild, _ := strings.Cut(b, "+")
	aParts, bParts := strings.Split(aVersion, "."), strings.Split(bVersion, ".")
	number := func(parts []string, i int) int {
		if i >= len(parts) {
			return 0
		}
		value, _ := strconv.Atoi(parts[i])
		return value
	}
	for i := range max(len(aParts), len(bParts)) {
		if order := number(aParts, i) - number(bParts, i); order != 0 {
			return order
		}
	}
	return number([]string{aBuild}, 0) - number([]string{bBuild}, 0)
}

// archiveName returns the file name used for a downloaded archive.
func archiveName(address string) string {
	if strings.HasSuffix(address, ".zip") {
		return "archive.zip"
	}
	return "archive.tar.gz"
}
