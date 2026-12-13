package scripts

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type upgradeFixture struct {
	root         string
	binDir       string
	haloydPath   string
	proxyPath    string
	unitDir      string
	logPath      string
	downloadPath string
}

func newUpgradeFixture(t *testing.T) upgradeFixture {
	return newUpgradeFixtureWithOptions(t, true)
}

// newUpgradeFixtureWithOptions creates the test environment. withProxy=false
// simulates a pre-split install (haloyd only) that triggers migration.
func newUpgradeFixtureWithOptions(t *testing.T, withProxy bool) upgradeFixture {
	t.Helper()

	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unitDir := filepath.Join(root, "units")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		t.Fatal(err)
	}

	f := upgradeFixture{
		root:         root,
		binDir:       binDir,
		haloydPath:   filepath.Join(binDir, "haloyd"),
		proxyPath:    filepath.Join(binDir, "haloy-proxy"),
		unitDir:      unitDir,
		logPath:      filepath.Join(root, "commands.log"),
		downloadPath: filepath.Join(root, "download-path.log"),
	}
	if withProxy {
		writeHaloydBinary(t, f.proxyPath, "v1.0.0", 0o750)
	}

	writeExecutable(t, filepath.Join(binDir, "id"), `#!/bin/sh
if [ "$1" = "-u" ]; then
    echo "${HALOY_TEST_UID:-0}"
    exit 0
fi
exit 0
`)

	writeExecutable(t, filepath.Join(binDir, "uname"), `#!/bin/sh
case "$1" in
    -s) echo "${HALOY_TEST_UNAME_S:-Linux}" ;;
    -m) echo "${HALOY_TEST_UNAME_M:-x86_64}" ;;
    *) /usr/bin/uname "$@" ;;
esac
`)

	writeExecutable(t, filepath.Join(binDir, "curl"), `#!/bin/sh
out=""
url=""
while [ "$#" -gt 0 ]; do
    case "$1" in
        -o)
            shift
            out="$1"
            ;;
        -*)
            ;;
        *)
            url="$1"
            ;;
    esac
    shift
done

asset() {
    if [ "${HALOY_BAD_DOWNLOAD:-}" = "1" ]; then
        printf '%s\n' '#!/bin/sh' 'exit 1'
    else
        printf '%s\n' \
            '#!/bin/sh' \
            "# $1" \
            'if [ -n "${HALOY_EXEC_LOG:-}" ]; then echo "$0" >> "$HALOY_EXEC_LOG"; fi' \
            'if [ "$1" = "version" ]; then' \
            '    if [ "$2" = "--json" ]; then' \
            '        if [ "${HALOY_MALFORMED_METADATA:-}" = "1" ]; then echo "{}"; exit 0; fi' \
            '        case "$0" in' \
            '            *haloy-proxy*) printf '\''{"version":"%s","proxy_generation":%s,"proxy_schema_version":%s}\\n'\'' "${HALOY_DOWNLOAD_VERSION:-v1.1.0}" "${HALOY_DOWNLOAD_PROXY_GENERATION:-1}" "${HALOY_DOWNLOAD_PROXY_SCHEMA:-1}" ;;' \
            '            *) printf '\''{"version":"%s","required_proxy_generation":%s,"required_proxy_schema_version":%s}\\n'\'' "${HALOY_DOWNLOAD_VERSION:-v1.1.0}" "${HALOY_REQUIRED_PROXY_GENERATION:-1}" "${HALOY_REQUIRED_PROXY_SCHEMA:-1}" ;;' \
            '        esac' \
            '        exit 0' \
            '    fi' \
            "    echo ${HALOY_DOWNLOAD_VERSION:-v1.1.0}" \
            '    exit 0' \
            'fi' \
            'exit 1'
    fi
}

case "$url" in
    http://proxy/v1/status)
        [ "${HALOY_STATUS_FAILURE:-}" != 1 ] || exit 7
        if [ -n "${HALOY_STATUS_RESPONSE:-}" ]; then
            echo "$HALOY_STATUS_RESPONSE"
            exit 0
        fi
        proxy="${HALOYD_TARGET%/*}/haloy-proxy"
        metadata=$("$proxy" version --json) || exit 1
        case "$metadata" in
            \{*) echo "$metadata" | sed 's/proxy_generation/generation/g; s/proxy_schema_version/schema_version/g' ;;
            *) printf '{"version":"%s","schema_version":1}\n' "$metadata" ;;
        esac
        ;;
    */checksums.txt)
        [ "${HALOY_FAIL_CHECKSUM_DOWNLOAD:-}" != 1 ] || exit 22
        for name in haloyd-linux-amd64 haloy-proxy-linux-amd64 haloyd-linux-arm64 haloy-proxy-linux-arm64; do
            if [ "$name" = "${HALOY_MISSING_CHECKSUM:-}" ]; then continue; fi
            hash=$(asset "$name" | sha256sum)
            echo "${hash%% *}  $name"
        done > "$out"
        ;;
    */releases/download/*)
        [ "${HALOY_FAIL_DOWNLOAD:-}" != 1 ] || exit 22
        echo "$out" >> "$HALOY_DOWNLOAD_PATH_LOG"
        asset "${url##*/}" > "$out"
        if [ "${url##*/}" = "${HALOY_CORRUPT_ASSET:-}" ]; then echo "# corrupt" >> "$out"; fi
        ;;
    *releases/latest*)
        [ -z "${HALOY_RELEASES_JSON:-}" ] || exit 22
        printf '{"tag_name":"%s"}\n' "${HALOY_LATEST_VERSION:-v1.1.0}"
        ;;
    *) echo "$HALOY_RELEASES_JSON" ;;
esac
`)

	writeExecutable(t, filepath.Join(binDir, "systemctl"), `#!/bin/sh
echo "systemctl $*" >> "$HALOY_TEST_LOG"
if [ "$1" = "daemon-reload" ] && [ "${HALOY_FAIL_RELOAD:-}" = "1" ]; then exit 1; fi
if [ "$1" = "enable" ] && [ "${HALOY_FAIL_ENABLE:-}" = "1" ]; then exit 1; fi
if [ "$1" = "stop" ]; then
    if ! grep -q "$HALOY_OLD_VERSION" "$HALOYD_TARGET"; then
        echo "stop happened after binary replacement" >&2
        exit 45
    fi
fi
if [ "$1" = "start" ] && [ "${HALOY_FAIL_START:-}" = "1" ]; then
    exit 1
fi
if [ "$1" = "is-active" ]; then
    if [ "${HALOY_INACTIVE:-}" = "1" ] || [ "$3" = "${HALOY_INACTIVE_SERVICE:-}" ]; then
        exit 3
    fi
    exit 0
fi
exit 0
`)

	writeExecutable(t, filepath.Join(binDir, "rc-service"), `#!/bin/sh
echo "rc-service $*" >> "$HALOY_TEST_LOG"
if [ "$2" = "stop" ]; then
    if ! grep -q "$HALOY_OLD_VERSION" "$HALOYD_TARGET"; then
        echo "stop happened after binary replacement" >&2
        exit 45
    fi
fi
if [ "$2" = "start" ] && [ "${HALOY_FAIL_START:-}" = "1" ]; then
    exit 1
fi
if [ "$2" = "status" ]; then
    if [ "${HALOY_INACTIVE:-}" = "1" ]; then
        exit 3
    fi
    exit 0
fi
exit 0
`)

	writeExecutable(t, filepath.Join(binDir, "setcap"), `#!/bin/sh
echo "setcap $*" >> "$HALOY_TEST_LOG"
if [ "${HALOY_FAIL_SETCAP:-}" = "1" ]; then
    exit 1
fi
exit 0
`)

	writeExecutable(t, filepath.Join(binDir, "rc-update"), "#!/bin/sh\nexit 0\n")
	writeMetadataBinary(t, f.haloydPath, "v1.0.0", 1, 1, false)
	return f
}

func writeExecutable(t *testing.T, path string, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeHaloydBinary(t *testing.T, path string, version string, mode os.FileMode) {
	t.Helper()
	body := "#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n    echo " + version + "\n    exit 0\nfi\nexit 1\n"
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func writeMetadataBinary(t *testing.T, path, version string, generation, schema int, proxy bool) {
	t.Helper()
	metadata := ""
	if proxy {
		metadata = fmt.Sprintf(`{"version":%q,"proxy_generation":%d,"proxy_schema_version":%d}`, version, generation, schema)
	} else {
		metadata = fmt.Sprintf(`{"version":%q,"required_proxy_generation":%d,"required_proxy_schema_version":%d}`, version, generation, schema)
	}
	body := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then\n    if [ \"$2\" = \"--json\" ]; then\n        echo '%s'\n    else\n        echo %s\n    fi\n    exit 0\nfi\nexit 1\n", metadata, version)
	if err := os.WriteFile(path, []byte(body), 0o750); err != nil {
		t.Fatal(err)
	}
}

func runUpgradeScript(t *testing.T, f upgradeFixture, env ...string) (string, error) {
	t.Helper()
	return runUpgradeScriptArgs(t, f, nil, env...)
}

func runUpgradeScriptArgs(t *testing.T, f upgradeFixture, args []string, env ...string) (string, error) {
	t.Helper()

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	cmdArgs := append([]string{filepath.Join(wd, "upgrade-server.sh")}, args...)
	cmd := exec.Command("sh", cmdArgs...)
	cmd.Env = append(
		os.Environ(),
		"PATH="+f.binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HALOY_UPGRADE_INIT_SYSTEM=systemd",
		"HALOY_UPGRADE_SLEEP_SECONDS=0",
		"HALOY_SYSTEMD_UNIT_DIR="+f.unitDir,
		"HALOY_INIT_D_DIR="+f.root,
		"HALOYD_TARGET="+f.haloydPath,
		"HALOY_OLD_VERSION=v1.0.0",
		"HALOY_TEST_LOG="+f.logPath,
		"HALOY_DOWNLOAD_PATH_LOG="+f.downloadPath,
	)
	cmd.Env = append(cmd.Env, env...)

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output

	err = cmd.Run()
	return output.String(), err
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpgradeServerRequiresRoot(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f, "HALOY_TEST_UID=501")
	if err == nil {
		t.Fatal("expected script to fail for non-root user")
	}
	if !strings.Contains(output, "must be run as root") {
		t.Fatalf("expected root error, got:\n%s", output)
	}
}

func TestUpgradeServerRejectsUnsupportedArchitecture(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f, "HALOY_TEST_UNAME_M=mips")
	if err == nil {
		t.Fatal("expected script to fail for unsupported architecture")
	}
	if !strings.Contains(output, "Unsupported architecture: mips") {
		t.Fatalf("expected unsupported architecture error, got:\n%s", output)
	}
	if _, err := os.Stat(f.logPath); !os.IsNotExist(err) {
		t.Fatalf("service manager should not have been called, log stat err=%v", err)
	}
}

func TestUpgradeServerRejectsInvalidDownloadBeforeStoppingService(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f, "HALOY_BAD_DOWNLOAD=1")
	if err == nil {
		t.Fatal("expected script to fail for invalid downloaded binary")
	}
	if !strings.Contains(output, "Downloaded binary failed verification") {
		t.Fatalf("expected verification error, got:\n%s", output)
	}
	if _, err := os.Stat(f.logPath); !os.IsNotExist(err) {
		t.Fatalf("service manager should not have been called, log stat err=%v", err)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("haloyd binary changed before service stop:\n%s", got)
	}
}

func TestUpgradeServerHandlesDownloadFailureBeforeStoppingService(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f, "HALOY_FAIL_DOWNLOAD=1")
	if err == nil {
		t.Fatal("expected script to fail when download fails")
	}
	if !strings.Contains(output, "Failed to download") {
		t.Fatalf("expected download error, got:\n%s", output)
	}
	if _, err := os.Stat(f.logPath); !os.IsNotExist(err) {
		t.Fatalf("service manager should not have been called, log stat err=%v", err)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("haloyd binary changed before service stop:\n%s", got)
	}
}

func TestUpgradeServerReplacesBinaryAfterServiceStop(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f)
	if err != nil {
		t.Fatalf("expected successful upgrade, got %v:\n%s", err, output)
	}

	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded binary, got:\n%s", got)
	}

	info, err := os.Stat(f.haloydPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o750 {
		t.Fatalf("upgraded binary mode = %v, want 0750", got)
	}

	downloadPath := strings.TrimSpace(readFile(t, f.downloadPath))
	if filepath.Dir(downloadPath) != f.binDir {
		t.Fatalf("download path = %q, want directory %q", downloadPath, f.binDir)
	}

	log := readFile(t, f.logPath)
	stopIndex := strings.Index(log, "systemctl stop haloyd")
	startIndex := strings.Index(log, "systemctl start haloyd")
	if stopIndex < 0 || startIndex < 0 || stopIndex > startIndex {
		t.Fatalf("expected stop before start, got log:\n%s", log)
	}

	if _, err := os.Stat(f.haloydPath + ".backup"); !os.IsNotExist(err) {
		t.Fatalf("backup should be removed after success, stat err=%v", err)
	}
}

func TestUpgradeServerRollsBackWhenServiceStartFails(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f, "HALOY_FAIL_START=1")
	if err == nil {
		t.Fatal("expected script to fail when service start fails")
	}
	if !strings.Contains(output, "Upgrade failed, attempting rollback") {
		t.Fatalf("expected rollback output, got:\n%s", output)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("expected rollback to restore old binary, got:\n%s", got)
	}

	log := readFile(t, f.logPath)
	if !strings.Contains(log, "systemctl restart haloyd") {
		t.Fatalf("expected rollback restart, got log:\n%s", log)
	}
}

func TestUpgradeServerDoesNotTouchProxyOnHaloydUpgrade(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f)
	if err != nil {
		t.Fatalf("expected successful upgrade, got %v:\n%s", err, output)
	}

	// The whole point of the split: upgrading haloyd never stops the proxy.
	log := readFile(t, f.logPath)
	if strings.Contains(log, "haloy-proxy stop") || strings.Contains(log, "stop haloy-proxy") {
		t.Fatalf("haloyd upgrade must not stop haloy-proxy, got log:\n%s", log)
	}
	if got := readFile(t, f.proxyPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("haloy-proxy binary must be untouched, got:\n%s", got)
	}
	if !strings.Contains(output, "haloy-proxy is compatible; leaving it running") {
		t.Fatalf("expected compatibility decision in output, got:\n%s", output)
	}
}

func TestUpgradeServerNotesStaleCompatibleProxy(t *testing.T) {
	f := newUpgradeFixture(t)

	// Proxy is compatible (generation/schema satisfied) but two releases
	// behind: the script must say so instead of silently leaving it.
	output, err := runUpgradeScript(t, f)
	if err != nil {
		t.Fatalf("expected successful upgrade, got %v:\n%s", err, output)
	}
	if !strings.Contains(output, "haloy-proxy is running v1.0.0 (release is v1.1.0)") {
		t.Fatalf("expected stale proxy note in output, got:\n%s", output)
	}
	if !strings.Contains(output, "curl -fsSL https://sh.haloy.dev/upgrade-server.sh | sh -s -- --component=proxy") {
		t.Fatalf("expected copy-pasteable curl proxy upgrade hint in output, got:\n%s", output)
	}
}

func TestUpgradeServerDoesNotNoteCurrentProxy(t *testing.T) {
	f := newUpgradeFixture(t)
	writeHaloydBinary(t, f.proxyPath, "v1.1.0", 0o750)

	output, err := runUpgradeScript(t, f)
	if err != nil {
		t.Fatalf("expected successful upgrade, got %v:\n%s", err, output)
	}
	if strings.Contains(output, "haloy-proxy is running") {
		t.Fatalf("current proxy must not produce a stale note, got:\n%s", output)
	}
}

func TestUpgradeServerUpgradesProxyFirstWhenGenerationIsRequired(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(
		t, f,
		"HALOY_REQUIRED_PROXY_GENERATION=2",
		"HALOY_DOWNLOAD_PROXY_GENERATION=2",
	)
	if err != nil {
		t.Fatalf("expected compatibility upgrade to succeed, got %v:\n%s", err, output)
	}

	if got := readFile(t, f.proxyPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded proxy, got:\n%s", got)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded haloyd, got:\n%s", got)
	}

	log := readFile(t, f.logPath)
	startProxy := strings.Index(log, "systemctl start haloy-proxy")
	stopHaloyd := strings.Index(log, "systemctl stop haloyd")
	if startProxy < 0 || stopHaloyd < 0 || startProxy > stopHaloyd {
		t.Fatalf("expected proxy upgrade before haloyd stop, got log:\n%s", log)
	}
}

func TestUpgradeServerUpgradesProxyWhenSchemaIsRequired(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(
		t, f,
		"HALOY_REQUIRED_PROXY_SCHEMA=2",
		"HALOY_DOWNLOAD_PROXY_SCHEMA=2",
	)
	if err != nil {
		t.Fatalf("expected schema-driven proxy upgrade to succeed, got %v:\n%s", err, output)
	}
	if !strings.Contains(output, "haloy-proxy is below the target server requirements") {
		t.Fatalf("expected proxy compatibility upgrade, got:\n%s", output)
	}
}

func TestUpgradeServerRepairsProxyWhenHaloydIsAlreadyCurrent(t *testing.T) {
	f := newUpgradeFixture(t)
	writeMetadataBinary(t, f.haloydPath, "v1.1.0", 2, 1, false)

	output, err := runUpgradeScript(
		t, f,
		"HALOY_DOWNLOAD_PROXY_GENERATION=2",
		"HALOY_OLD_VERSION=v1.1.0",
	)
	if err != nil {
		t.Fatalf("expected proxy repair to succeed, got %v:\n%s", err, output)
	}
	log := readFile(t, f.logPath)
	if !strings.Contains(log, "systemctl stop haloy-proxy") {
		t.Fatalf("expected proxy restart, got log:\n%s", log)
	}
	if strings.Contains(log, "systemctl stop haloyd") {
		t.Fatalf("current haloyd must not restart, got log:\n%s", log)
	}
}

func TestUpgradeServerDoesNotDowngradeNewerCompatibleProxy(t *testing.T) {
	f := newUpgradeFixture(t)
	writeMetadataBinary(t, f.proxyPath, "v1.0.0", 3, 2, true)

	output, err := runUpgradeScript(
		t, f,
		"HALOY_REQUIRED_PROXY_GENERATION=2",
		"HALOY_REQUIRED_PROXY_SCHEMA=2",
	)
	if err != nil {
		t.Fatalf("expected upgrade to succeed, got %v:\n%s", err, output)
	}
	log := readFile(t, f.logPath)
	if strings.Contains(log, "stop haloy-proxy") {
		t.Fatalf("newer compatible proxy must not restart, got log:\n%s", log)
	}
}

func TestUpgradeServerRejectsMalformedCompatibilityMetadataBeforeStoppingServices(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f, "HALOY_MALFORMED_METADATA=1")
	if err == nil {
		t.Fatal("expected malformed metadata to fail")
	}
	if !strings.Contains(output, "Could not read proxy compatibility metadata") {
		t.Fatalf("expected metadata error, got:\n%s", output)
	}
	if _, err := os.Stat(f.logPath); !os.IsNotExist(err) {
		t.Fatalf("services must not be touched, log stat err=%v", err)
	}
}

func TestUpgradeServerProxyComponent(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScriptArgs(t, f, []string{"--component=proxy"})
	if err != nil {
		t.Fatalf("expected successful proxy upgrade, got %v:\n%s", err, output)
	}

	if got := readFile(t, f.proxyPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded proxy binary, got:\n%s", got)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("haloyd binary must be untouched on proxy upgrade, got:\n%s", got)
	}

	log := readFile(t, f.logPath)
	stopIndex := strings.Index(log, "systemctl stop haloy-proxy")
	startIndex := strings.Index(log, "systemctl start haloy-proxy")
	if stopIndex < 0 || startIndex < 0 || stopIndex > startIndex {
		t.Fatalf("expected proxy stop before start, got log:\n%s", log)
	}
	if strings.Contains(log, "systemctl stop haloyd") {
		t.Fatalf("proxy upgrade must not stop haloyd, got log:\n%s", log)
	}
}

func TestUpgradeServerProxyComponentEnvVar(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScript(t, f, "COMPONENT=proxy")
	if err != nil {
		t.Fatalf("expected successful proxy upgrade via COMPONENT env var, got %v:\n%s", err, output)
	}

	if got := readFile(t, f.proxyPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded proxy binary, got:\n%s", got)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("haloyd binary must be untouched on proxy upgrade, got:\n%s", got)
	}

	// Invalid COMPONENT env var must fail fast before touching services.
	fBad := newUpgradeFixture(t)
	output, err = runUpgradeScript(t, fBad, "COMPONENT=bogus")
	if err == nil {
		t.Fatalf("expected failure for invalid COMPONENT env var, got:\n%s", output)
	}
	if !strings.Contains(output, "Unknown component 'bogus'") {
		t.Fatalf("expected unknown component error, got:\n%s", output)
	}
}

func TestUpgradeServerProxyComponentPiped(t *testing.T) {
	f := newUpgradeFixture(t)

	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	scriptBytes, err := os.ReadFile(filepath.Join(wd, "upgrade-server.sh"))
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("sh", "-s", "--", "--component=proxy")
	cmd.Stdin = bytes.NewReader(scriptBytes)
	cmd.Env = append(
		os.Environ(),
		"PATH="+f.binDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HALOY_UPGRADE_INIT_SYSTEM=systemd",
		"HALOY_UPGRADE_SLEEP_SECONDS=0",
		"HALOY_SYSTEMD_UNIT_DIR="+f.unitDir,
		"HALOY_INIT_D_DIR="+f.root,
		"HALOYD_TARGET="+f.haloydPath,
		"HALOY_OLD_VERSION=v1.0.0",
		"HALOY_TEST_LOG="+f.logPath,
		"HALOY_DOWNLOAD_PATH_LOG="+f.downloadPath,
	)

	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		t.Fatalf("expected successful piped proxy upgrade, got %v:\n%s", err, output.String())
	}
	if got := readFile(t, f.proxyPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded proxy binary, got:\n%s", got)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("haloyd binary must be untouched on proxy upgrade, got:\n%s", got)
	}
}

func TestUpgradeServerReappliesSetcapOnProxyForOpenRC(t *testing.T) {
	f := newUpgradeFixture(t)

	output, err := runUpgradeScriptArgs(t, f, []string{"--component=proxy"}, "HALOY_UPGRADE_INIT_SYSTEM=openrc")
	if err != nil {
		t.Fatalf("expected successful OpenRC proxy upgrade, got %v:\n%s", err, output)
	}

	log := readFile(t, f.logPath)
	if !strings.Contains(log, "rc-service haloy-proxy stop") {
		t.Fatalf("expected OpenRC proxy stop, got log:\n%s", log)
	}
	if !strings.Contains(log, "setcap cap_net_bind_service=+ep "+f.proxyPath) {
		t.Fatalf("expected setcap on the proxy binary, got log:\n%s", log)
	}
}

func TestUpgradeServerMigratesPreSplitInstall(t *testing.T) {
	f := newUpgradeFixtureWithOptions(t, false)

	// Pre-split installs have a haloyd unit with the bind capability.
	oldUnit := "[Unit]\nDescription=Haloy Daemon\n[Service]\nAmbientCapabilities=CAP_NET_BIND_SERVICE\n"
	if err := os.WriteFile(filepath.Join(f.unitDir, "haloyd.service"), []byte(oldUnit), 0o644); err != nil {
		t.Fatal(err)
	}

	output, err := runUpgradeScript(t, f)
	if err != nil {
		t.Fatalf("expected successful migration, got %v:\n%s", err, output)
	}

	if got := readFile(t, f.proxyPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected haloy-proxy to be installed, got:\n%s", got)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded haloyd binary, got:\n%s", got)
	}

	// Ordering: stop old haloyd (releases 80/443), start proxy immediately,
	// then start new haloyd.
	log := readFile(t, f.logPath)
	stopHaloyd := strings.Index(log, "systemctl stop haloyd")
	startProxy := strings.Index(log, "systemctl start haloy-proxy")
	startHaloyd := strings.Index(log, "systemctl start haloyd")
	if stopHaloyd < 0 || startProxy < 0 || startHaloyd < 0 ||
		stopHaloyd > startProxy || startProxy > startHaloyd {
		t.Fatalf("expected stop haloyd -> start haloy-proxy -> start haloyd, got log:\n%s", log)
	}

	proxyUnit := readFile(t, filepath.Join(f.unitDir, "haloy-proxy.service"))
	if !strings.Contains(proxyUnit, "AmbientCapabilities=CAP_NET_BIND_SERVICE") {
		t.Fatalf("proxy unit must hold the bind capability:\n%s", proxyUnit)
	}

	haloydUnit := readFile(t, filepath.Join(f.unitDir, "haloyd.service"))
	if strings.Contains(haloydUnit, "AmbientCapabilities") {
		t.Fatalf("migrated haloyd unit must not keep the bind capability:\n%s", haloydUnit)
	}
	if !strings.Contains(haloydUnit, "Wants=network-online.target haloy-proxy.service") {
		t.Fatalf("migrated haloyd unit must want haloy-proxy:\n%s", haloydUnit)
	}
	if strings.Contains(haloydUnit, "Requires=haloy-proxy") {
		t.Fatalf("haloyd must not hard-require haloy-proxy (restart coupling):\n%s", haloydUnit)
	}

	if _, err := os.Stat(f.haloydPath + ".backup"); !os.IsNotExist(err) {
		t.Fatalf("binary backup should be removed after success, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, "haloyd.service.backup")); !os.IsNotExist(err) {
		t.Fatalf("unit backup should be removed after success, stat err=%v", err)
	}
}

func TestUpgradeServerMigrationRollsBackWhenProxyStartFails(t *testing.T) {
	f := newUpgradeFixtureWithOptions(t, false)

	oldUnit := "[Unit]\nDescription=Haloy Daemon OLD\n[Service]\nAmbientCapabilities=CAP_NET_BIND_SERVICE\n"
	if err := os.WriteFile(filepath.Join(f.unitDir, "haloyd.service"), []byte(oldUnit), 0o644); err != nil {
		t.Fatal(err)
	}

	output, err := runUpgradeScript(t, f, "HALOY_FAIL_START=1")
	if err == nil {
		t.Fatal("expected migration to fail when service start fails")
	}
	if !strings.Contains(output, "Upgrade failed, attempting rollback") {
		t.Fatalf("expected rollback output, got:\n%s", output)
	}

	// haloyd binary and unit must be back to the pre-split state, and haloyd
	// must be restarted so the server keeps serving traffic the old way.
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("expected rollback to keep old haloyd binary, got:\n%s", got)
	}
	if got := readFile(t, filepath.Join(f.unitDir, "haloyd.service")); got != oldUnit {
		t.Fatalf("expected haloyd unit restored, got:\n%s", got)
	}
	log := readFile(t, f.logPath)
	if !strings.Contains(log, "systemctl restart haloyd") {
		t.Fatalf("expected rollback restart of haloyd, got log:\n%s", log)
	}

	// The partial proxy install must be fully undone, otherwise the next run
	// would treat the server as already split and never start the proxy.
	if _, err := os.Stat(f.proxyPath); !os.IsNotExist(err) {
		t.Fatalf("expected rollback to remove the proxy binary, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(f.unitDir, "haloy-proxy.service")); !os.IsNotExist(err) {
		t.Fatalf("expected rollback to remove the proxy unit, stat err=%v", err)
	}
}

func TestUpgradeServerRetryAfterFailedMigrationMigratesAgain(t *testing.T) {
	f := newUpgradeFixtureWithOptions(t, false)

	oldUnit := "[Unit]\nDescription=Haloy Daemon OLD\n[Service]\nAmbientCapabilities=CAP_NET_BIND_SERVICE\n"
	if err := os.WriteFile(filepath.Join(f.unitDir, "haloyd.service"), []byte(oldUnit), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := runUpgradeScript(t, f, "HALOY_FAIL_START=1"); err == nil {
		t.Fatal("expected first migration attempt to fail")
	}

	// The retry must detect the pre-split install again and migrate.
	output, err := runUpgradeScript(t, f)
	if err != nil {
		t.Fatalf("expected retry to migrate successfully, got %v:\n%s", err, output)
	}
	if !strings.Contains(output, "migrating to the split proxy setup") {
		t.Fatalf("expected retry to run the migration path, got:\n%s", output)
	}
	if got := readFile(t, f.proxyPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected haloy-proxy installed on retry, got:\n%s", got)
	}
	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.1.0") {
		t.Fatalf("expected upgraded haloyd on retry, got:\n%s", got)
	}
	if got := readFile(t, filepath.Join(f.unitDir, "haloyd.service")); strings.Contains(got, "AmbientCapabilities") {
		t.Fatalf("expected rewritten haloyd unit on retry, got:\n%s", got)
	}
}

func TestUpgradeServerMigrationRollbackRestoresSetcapOnOpenRC(t *testing.T) {
	f := newUpgradeFixtureWithOptions(t, false)

	// OpenRC uses an init script instead of a systemd unit.
	oldInit := "#!/sbin/openrc-run\n# OLD pre-split haloyd script\n"
	initPath := filepath.Join(f.root, "haloyd")
	if err := os.WriteFile(initPath, []byte(oldInit), 0o755); err != nil {
		t.Fatal(err)
	}

	// HALOY_INACTIVE makes the post-upgrade is-active check fail, forcing a
	// rollback after the haloyd binary was already replaced.
	output, err := runUpgradeScript(t, f, "HALOY_UPGRADE_INIT_SYSTEM=openrc", "HALOY_INACTIVE=1")
	if err == nil {
		t.Fatal("expected migration to fail when the service is inactive")
	}
	if !strings.Contains(output, "Upgrade failed, attempting rollback") {
		t.Fatalf("expected rollback output, got:\n%s", output)
	}

	if got := readFile(t, f.haloydPath); !strings.Contains(got, "v1.0.0") {
		t.Fatalf("expected rollback to restore old haloyd binary, got:\n%s", got)
	}
	if got := readFile(t, initPath); got != oldInit {
		t.Fatalf("expected haloyd init script restored, got:\n%s", got)
	}

	// The restored pre-split haloyd binds 80/443 itself and cp -p drops the
	// capability xattr, so rollback must re-grant it.
	log := readFile(t, f.logPath)
	if !strings.Contains(log, "setcap cap_net_bind_service=+ep "+f.haloydPath) {
		t.Fatalf("expected setcap re-applied to restored haloyd, got log:\n%s", log)
	}
	if _, err := os.Stat(f.proxyPath); !os.IsNotExist(err) {
		t.Fatalf("expected rollback to remove the proxy binary, stat err=%v", err)
	}
}

func TestUpgradeServerMigrationRewritesHaloydInitScriptOnOpenRC(t *testing.T) {
	f := newUpgradeFixtureWithOptions(t, false)

	oldInit := "#!/sbin/openrc-run\n# OLD pre-split haloyd script\n"
	initPath := filepath.Join(f.root, "haloyd")
	if err := os.WriteFile(initPath, []byte(oldInit), 0o755); err != nil {
		t.Fatal(err)
	}

	output, err := runUpgradeScript(t, f, "HALOY_UPGRADE_INIT_SYSTEM=openrc")
	if err != nil {
		t.Fatalf("expected successful OpenRC migration, got %v:\n%s", err, output)
	}

	proxyInit := readFile(t, filepath.Join(f.root, "haloy-proxy"))
	if !strings.Contains(proxyInit, "openrc-run") || !strings.Contains(proxyInit, f.proxyPath) {
		t.Fatalf("expected haloy-proxy init script, got:\n%s", proxyInit)
	}

	haloydInit := readFile(t, initPath)
	if !strings.Contains(haloydInit, "after firewall haloy-proxy") {
		t.Fatalf("expected migrated haloyd init script ordered after haloy-proxy, got:\n%s", haloydInit)
	}

	log := readFile(t, f.logPath)
	if !strings.Contains(log, "setcap cap_net_bind_service=+ep "+f.proxyPath) {
		t.Fatalf("expected setcap on the proxy binary during migration, got log:\n%s", log)
	}
	if _, err := os.Stat(initPath + ".backup"); !os.IsNotExist(err) {
		t.Fatalf("init script backup should be removed after success, stat err=%v", err)
	}
}

func TestReleaseWorkflowReferencesOnlyNativeServerArtifacts(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	workflowPath := filepath.Join(filepath.Dir(wd), ".github", "workflows", "release-tag.yaml")
	workflow := readFile(t, workflowPath)

	for _, legacy := range []string{
		"haloyadm",
		"haloy-haloyd",
		"docker/build-push-action",
		"docker/login-action",
	} {
		if strings.Contains(workflow, legacy) {
			t.Fatalf("release workflow still references legacy artifact %q", legacy)
		}
	}

	for _, current := range []string{
		"dist/haloyd-linux-amd64",
		"dist/haloyd-linux-arm64",
		"dist/haloy-proxy-linux-amd64",
		"dist/haloy-proxy-linux-arm64",
		"dist/checksums.txt",
	} {
		if !strings.Contains(workflow, current) {
			t.Fatalf("release workflow does not publish %q", current)
		}
	}
}

func requireAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be absent, stat err=%v", path, err)
		}
	}
}

func TestUpgradeServerPartialBackupNeverReplacesOriginal(t *testing.T) {
	for _, mode := range []string{"haloyd", "proxy", "migrate"} {
		t.Run(mode, func(t *testing.T) {
			f := newUpgradeFixtureWithOptions(t, mode != "migrate")
			target := f.haloydPath
			var args []string
			if mode == "proxy" {
				target = f.proxyPath
				args = []string{"--component=proxy"}
			}
			original := readFile(t, target)
			writeExecutable(t, filepath.Join(f.binDir, "cp"), `#!/bin/sh
printf 'truncated' > "$3"
exit 1
`)
			output, err := runUpgradeScriptArgs(t, f, args)
			if err == nil || !strings.Contains(output, "Failed to back up") {
				t.Fatalf("expected backup failure, got %v:\n%s", err, output)
			}
			if got := readFile(t, target); got != original {
				t.Fatalf("failed backup changed the original binary:\n%s", got)
			}
			if log, _ := os.ReadFile(f.logPath); bytes.Contains(log, []byte("stop")) {
				t.Fatalf("service was stopped before backup succeeded:\n%s", log)
			}
			if backups, err := filepath.Glob(target + ".backup*"); err != nil || len(backups) != 0 {
				t.Fatalf("incomplete backups left behind: %v, %v", backups, err)
			}
			if mode == "migrate" {
				requireAbsent(t, f.proxyPath)
			}
		})
	}
}

func TestUpgradeServerMigrationSetupFailureCanRetry(t *testing.T) {
	for _, tc := range []struct {
		name, init, failure string
	}{
		{"capability", "openrc", "HALOY_FAIL_SETCAP=1"},
		{"service setup", "systemd", "HALOY_FAIL_RELOAD=1"},
		{"enable", "systemd", "HALOY_FAIL_ENABLE=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpgradeFixtureWithOptions(t, false)
			oldBinary := readFile(t, f.haloydPath)
			daemonUnit := filepath.Join(f.unitDir, "haloyd.service")
			proxyUnit := filepath.Join(f.unitDir, "haloy-proxy.service")
			if tc.init == "openrc" {
				daemonUnit = filepath.Join(f.root, "haloyd")
				proxyUnit = filepath.Join(f.root, "haloy-proxy")
			}
			const oldUnit = "# old haloyd service\n"
			writeExecutable(t, daemonUnit, oldUnit)
			initEnv := "HALOY_UPGRADE_INIT_SYSTEM=" + tc.init
			output, err := runUpgradeScript(t, f, initEnv, tc.failure)
			if err == nil || !strings.Contains(output, "attempting rollback") {
				t.Fatalf("expected migration rollback, got %v:\n%s", err, output)
			}
			requireAbsent(t, f.proxyPath, proxyUnit, daemonUnit+".backup", f.haloydPath+".backup")
			if readFile(t, daemonUnit) != oldUnit || readFile(t, f.haloydPath) != oldBinary {
				t.Fatal("failed migration changed original service or binary")
			}
			output, err = runUpgradeScript(t, f, initEnv)
			if err != nil || !strings.Contains(output, "migrating to the split proxy setup") {
				t.Fatalf("expected migration on retry, got %v:\n%s", err, output)
			}
		})
	}
}

func TestUpgradeServerChecksRunningProxyBeforeSuccess(t *testing.T) {
	for _, tc := range []struct {
		name, component, failure, message string
		current                           bool
	}{
		{"inactive before upgrade", "haloyd", "HALOY_INACTIVE_SERVICE=haloy-proxy", "not running", false},
		{"current but inactive", "haloyd", "HALOY_INACTIVE_SERVICE=haloy-proxy", "not running", true},
		{"proxy only", "proxy", "HALOY_INACTIVE_SERVICE=haloy-proxy", "not running", true},
		{"unreachable", "haloyd", "HALOY_STATUS_FAILURE=1", "not responding", false},
		{"stale process", "haloyd", `HALOY_STATUS_RESPONSE={"version":"v0.9.0","schema_version":1}`, "does not match", false},
		{"wrong generation", "haloyd", `HALOY_STATUS_RESPONSE={"version":"v1.0.0","generation":2,"schema_version":1}`, "does not match", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpgradeFixture(t)
			if tc.current {
				writeMetadataBinary(t, f.haloydPath, "v1.1.0", 1, 1, false)
				writeMetadataBinary(t, f.proxyPath, "v1.1.0", 1, 1, true)
			}
			output, err := runUpgradeScript(t, f, "COMPONENT="+tc.component, tc.failure)
			if err == nil || !strings.Contains(output, tc.message) || strings.Contains(output, "completed successfully") {
				t.Fatalf("expected proxy health error, got %v:\n%s", err, output)
			}
			if log := readFile(t, f.logPath); strings.Contains(log, "stop") {
				t.Fatalf("stopped service before verifying proxy health:\n%s", log)
			}
		})
	}
}

func TestUpgradeServerRollsBackUnresponsiveNewProxy(t *testing.T) {
	f := newUpgradeFixture(t)
	original := readFile(t, f.proxyPath)
	output, err := runUpgradeScript(t, f, "COMPONENT=proxy", "HALOY_STATUS_FAILURE=1")
	if err == nil || !strings.Contains(output, "attempting rollback") || readFile(t, f.proxyPath) != original {
		t.Fatalf("expected proxy rollback, got %v:\n%s", err, output)
	}
	if log := readFile(t, f.logPath); !strings.Contains(log, "systemctl restart haloy-proxy") {
		t.Fatalf("expected restart of original proxy:\n%s", log)
	}
}

func TestUpgradeServerRejectsUnverifiedDownloadsBeforeExecution(t *testing.T) {
	for _, tc := range []struct {
		name, component, failure string
	}{
		{"manifest unavailable", "haloyd", "HALOY_FAIL_CHECKSUM_DOWNLOAD=1"},
		{"missing exact asset", "haloyd", "HALOY_MISSING_CHECKSUM=haloyd-linux-amd64"},
		{"bad server digest", "haloyd", "HALOY_CORRUPT_ASSET=haloyd-linux-amd64"},
		{"bad proxy digest", "proxy", "HALOY_CORRUPT_ASSET=haloy-proxy-linux-amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpgradeFixture(t)
			execLog := filepath.Join(f.root, "executed")
			output, err := runUpgradeScript(t, f, "COMPONENT="+tc.component, tc.failure, "HALOY_EXEC_LOG="+execLog)
			if err == nil || !strings.Contains(strings.ToLower(output), "checksum") {
				t.Fatalf("expected checksum error, got %v:\n%s", err, output)
			}
			requireAbsent(t, f.logPath, execLog, filepath.Join(f.binDir, ".haloy-upgrade.lock"))
		})
	}
}

func TestUpgradeServerRefusesConcurrentComponentUpgrade(t *testing.T) {
	f := newUpgradeFixture(t)
	writeExecutable(t, filepath.Join(f.binDir, "systemctl"), `#!/bin/sh
if [ "$1 $2" = "stop haloyd" ]; then
    sh ./upgrade-server.sh --component=proxy > "$HALOY_TEST_LOG" 2>&1 && exit 1
fi
exit 0
`)
	output, err := runUpgradeScript(t, f)
	if err != nil || !strings.Contains(readFile(t, f.logPath), "Cannot acquire upgrade lock") {
		t.Fatalf("expected only outer upgrade to proceed, got %v:\n%s", err, output)
	}
	requireAbsent(t, filepath.Join(f.binDir, ".haloy-upgrade.lock"))
	output, err = runUpgradeScript(t, f, "COMPONENT=proxy")
	if err != nil {
		t.Fatalf("expected subsequent proxy upgrade to succeed, got %v:\n%s", err, output)
	}
}

func TestUpgradeServerComparesReleaseVersions(t *testing.T) {
	for _, tc := range []struct {
		installed, release string
		upgrade            bool
	}{
		{"v1.2.0", "v1.1.0", false},
		{"v1.0.10", "v1.0.9", false},
		{"v1.0.0-beta.10", "v1.0.0-beta.9", false},
		{"v1.0.0-beta.9", "v1.0.0-beta.10", true},
		{"v1.0.0-beta", "v1.0.0-beta.1", true},
		{"v1.0.0-rc.1", "v1.0.0-beta.10", false},
		{"v1.0.0", "v1.0.0-rc.2", false},
		{"1.0.0-rc.1", "v1.0.0", true},
		{"1.0.0+build.1", "v1.0.0", false},
	} {
		t.Run(tc.installed+" to "+tc.release, func(t *testing.T) {
			f := newUpgradeFixture(t)
			writeMetadataBinary(t, f.haloydPath, tc.installed, 1, 1, false)
			writeMetadataBinary(t, f.proxyPath, tc.installed, 1, 1, true)
			env := []string{"HALOY_LATEST_VERSION=" + tc.release, "HALOY_DOWNLOAD_VERSION=" + tc.release, "HALOY_OLD_VERSION=" + tc.installed}
			output, err := runUpgradeScript(t, f, env...)
			if err != nil || strings.Contains(output, "--component=proxy") != tc.upgrade {
				t.Fatalf("unexpected server upgrade or proxy hint, got %v:\n%s", err, output)
			}
			expected := tc.installed
			if tc.upgrade {
				expected = tc.release
			}
			output, err = runUpgradeScriptArgs(t, f, []string{"--component=proxy"}, append(env, "HALOY_OLD_VERSION="+expected)...)
			if err != nil {
				t.Fatalf("unexpected proxy upgrade error %v:\n%s", err, output)
			}
			for _, path := range []string{f.haloydPath, f.proxyPath} {
				version, err := exec.Command(path, "version").Output()
				if err != nil || strings.TrimSpace(string(version)) != expected {
					t.Fatalf("%s version = %q, %v, want %s", path, version, err, expected)
				}
			}
			if !tc.upgrade {
				requireAbsent(t, f.downloadPath)
			}
		})
	}
}

func TestUpgradeServerUsesFirstCompactPrerelease(t *testing.T) {
	f := newUpgradeFixture(t)
	output, err := runUpgradeScript(t, f,
		`HALOY_RELEASES_JSON=[{"tag_name":"v1.2.0-beta.10"},{"tag_name":"v1.2.0-beta.9"}]`,
		"HALOY_DOWNLOAD_VERSION=v1.2.0-beta.10")
	if err != nil || !strings.Contains(output, "Latest version: v1.2.0-beta.10") {
		t.Fatalf("expected first prerelease, got %v:\n%s", err, output)
	}
}

func TestUpgradeServerNeverDowngradesForCompatibility(t *testing.T) {
	f := newUpgradeFixture(t)
	writeMetadataBinary(t, f.proxyPath, "v1.2.0", 1, 1, true)
	output, err := runUpgradeScript(t, f, "HALOY_REQUIRED_PROXY_GENERATION=2")
	if err == nil || !strings.Contains(output, "Refusing to downgrade haloy-proxy") {
		t.Fatalf("expected downgrade refusal, got %v:\n%s", err, output)
	}
	requireAbsent(t, f.logPath)
}

func TestUpgradeServerProxyOnlyRespectsInstalledServerRequirements(t *testing.T) {
	f := newUpgradeFixture(t)
	writeMetadataBinary(t, f.haloydPath, "v1.2.0", 3, 1, false)
	output, err := runUpgradeScript(t, f, "COMPONENT=proxy", "HALOY_DOWNLOAD_PROXY_GENERATION=2")
	if err == nil || !strings.Contains(output, "does not satisfy required generation 3") {
		t.Fatalf("expected incompatible proxy refusal, got %v:\n%s", err, output)
	}
	requireAbsent(t, f.logPath)
}

func TestUpgradeServerRepairsSysVinitLaunch(t *testing.T) {
	f := newUpgradeFixture(t)
	pidFile := filepath.Join(f.root, "haloyd.pid")
	logFile := filepath.Join(f.root, "haloyd.log")
	daemon := filepath.Join(f.root, "haloyd")
	// Model the old installer with local configuration and no real service.
	writeExecutable(t, daemon, fmt.Sprintf(`#!/bin/sh
# local change
NAME=haloyd
DAEMON=%q
DAEMON_ARGS=serve
USER=haloy
PIDFILE=%q
LOGFILE=%q
start() {
    su -s /bin/sh -c "nohup $DAEMON $DAEMON_ARGS >> $LOGFILE 2>&1 & echo \$! > $PIDFILE" "$USER"
    echo "$NAME started"
}
if [ "$1" = start ]; then start; fi
`, f.haloydPath, pidFile, logFile))
	writeExecutable(t, filepath.Join(f.root, "haloy-proxy"), "#!/bin/sh\nexit 0\n")
	// Only the parent init script can create the PID file and open the log.
	writeExecutable(t, filepath.Join(f.binDir, "su"), `#!/bin/sh
case "$4" in *haloyd.pid*|*haloyd.log*) exit 1 ;; esac
if [ "${HALOY_FAIL_SU:-}" = 1 ]; then exit 1; fi
echo "$PPID"
echo "daemon log" >&2
`)
	output, err := runUpgradeScript(t, f, "HALOY_UPGRADE_INIT_SYSTEM=sysvinit")
	if err != nil {
		t.Fatalf("expected SysVinit upgrade, got %v:\n%s", err, output)
	}
	if readFile(t, pidFile) == "" || readFile(t, logFile) != "daemon log\n" || !strings.Contains(readFile(t, daemon), "# local change") {
		t.Fatal("init script failed to capture PID/log output or preserve local settings")
	}
	cmd := exec.Command(daemon, "start")
	cmd.Env = append(os.Environ(), "PATH="+f.binDir+":"+os.Getenv("PATH"), "HALOY_FAIL_SU=1")
	if out, err := cmd.CombinedOutput(); err == nil || strings.Contains(string(out), "haloyd started") {
		t.Fatalf("expected su failure to propagate, got %v:\n%s", err, out)
	}
	requireAbsent(t, pidFile)
}

func TestSysVinitInstallAndMigrationShareLaunchCode(t *testing.T) {
	upgrade := readFile(t, "upgrade-server.sh")
	_, rest, ok := strings.Cut(upgrade, "sysvinit_launch() {\n    cat << 'EOF'\n")
	launch, _, end := strings.Cut(rest, "\nEOF\n")
	if !ok || !end || !strings.Contains(readFile(t, "install-haloyd.sh"), launch) {
		t.Fatal("SysVinit launch code should match for installation and migration")
	}
}

func TestUpgradeServerProxyOnlyHandlesLegacyServer(t *testing.T) {
	for _, tc := range []struct {
		message string
		legacy  bool
	}{
		{"unknown flag: --json", true},
		{"could not read metadata", false},
	} {
		t.Run(tc.message, func(t *testing.T) {
			f := newUpgradeFixture(t)
			writeExecutable(t, f.haloydPath, `#!/bin/sh
if [ "$2" = "--json" ]; then
    echo "$HALOY_VERSION_ERROR" >&2
    exit 1
fi
echo v1.0.0
`)
			output, err := runUpgradeScript(t, f, "COMPONENT=proxy", "HALOY_VERSION_ERROR="+tc.message)
			if (err == nil) != tc.legacy {
				t.Fatalf("unexpected response to server version error, got %v:\n%s", err, output)
			}
			if !tc.legacy {
				requireAbsent(t, f.logPath, f.downloadPath)
			}
		})
	}
}

func TestUpgradeServerInterruptedStopRestartsService(t *testing.T) {
	f := newUpgradeFixture(t)
	old := readFile(t, f.haloydPath)
	writeExecutable(t, filepath.Join(f.binDir, "systemctl"), `#!/bin/sh
echo "$*" >> "$HALOY_TEST_LOG"
if [ "$1" = stop ]; then kill -TERM "$PPID"; fi
exit 0
`)
	output, err := runUpgradeScript(t, f)
	if err == nil || !strings.Contains(output, "attempting rollback") {
		t.Fatalf("expected rollback on TERM, got %v:\n%s", err, output)
	}
	if readFile(t, f.haloydPath) != old || !strings.Contains(readFile(t, f.logPath), "restart haloyd") {
		t.Fatal("expected original haloyd to be restarted on interruption")
	}
	requireAbsent(t, f.haloydPath+".backup", filepath.Join(f.binDir, ".haloy-upgrade.lock"))
}
