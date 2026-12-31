// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package seed

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/shoenig/test/must"
	"go.yaml.in/yaml/v3"
)

const multipartData = "Content-Type: multipart/mixed; boundary=\"b\"\nMIME-Version: 1.0\n\n" +
	"--b\nContent-Type: text/cloud-config\n\npackages: [git]\n--b--\n"

func zip(s string) string {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, _ = w.Write([]byte(s))
	_ = w.Close()
	return buf.String()
}

func TestCheckUserData(t *testing.T) {
	ci.Parallel(t)
	for name, data := range map[string]string{
		"nothing":         "",
		"only spaces":     " \n",
		"cloud-config":    "#cloud-config\npackages: [git]\nusers:\n  - name: a\n",
		"other line ends": "#cloud-config\r\npackages: [git]\r\n",
		"spaces in front": "\n  \n#cloud-config\npackages: [git]\n",
		"capital letters": "#Cloud-Config\npackages: [git]\n",
		"only the header": "#cloud-config\n# nothing\n",
		"one document":    "#cloud-config\n---\na: 1\n...\n",
		"anchor":          "#cloud-config\na: &x [1]\nb: *x\n",
		"script":          "#!/bin/sh\n- [no yaml\n",
		"multipart":       multipartData,
		"archive":         "#cloud-config-archive\n- type: text/cloud-config\n  content: |\n    a: 1\n",
		"patch":           "#cloud-config-jsonp\n[{ \"op\": \"add\" }]\n",
		"template":        "## template: jinja\n#cloud-config\n{% if a %}\na: 1\n{% endif %}\n",
		"include":         "#include\nhttps://example.com/a\n",
		"boothook":        "#cloud-boothook\n#!/bin/sh\n",
		"part handler":    "#part-handler\n",
		"packed":          zip("#cloud-config\npackages: [git]\n"),
		"packed script":   zip("#!/bin/sh\n"),
		"longest YAML":    "#cloud-config\n" + strings.Repeat("#", maxYAML-14),
		"long script":     "#!/bin/sh\n" + strings.Repeat("#", maxYAML),
	} {
		must.NoError(t, CheckUserData([]byte(data)), must.Sprint(name))
	}

	const secret = "hunter2"
	for name, c := range map[string]struct{ data, want string }{
		"list":                {"#cloud-config\n- " + secret + "\n", "map"},
		"text":                {"#cloud-config\n" + secret + "\n", "map"},
		"bad indent":          {"#cloud-config\nkeys: [\"" + secret + "\"]\n  bad: [indent\n", "line"},
		"tab":                 {"#cloud-config\na:\n\t" + secret + ": 1\n", "YAML"},
		"unknown anchor":      {"#cloud-config\npassword: *" + secret + "\n", "YAML"},
		"bad escape":          {"#cloud-config\npassword: \"\\" + secret + "\"\n", "YAML"},
		"unknown directive":   {"#cloud-config\n%" + secret + " a\n---\na: 1\n", "YAML"},
		"not UTF-8":           {"#cloud-config\npassword: " + secret + "\xff\n", "YAML"},
		"two documents":       {"#cloud-config\na: 1\n---\nb: " + secret + "\n", "one document"},
		"error in the second": {"#cloud-config\na: 1\n---\nb: [" + secret + "\n", "one document"},
		"archive is no list":  {"#cloud-config-archive\na: " + secret + "\n", "list"},
		"no header":           {"password: " + secret + "\n", "#cloud-config"},
		"byte order mark":     {"\ufeff#cloud-config\na: " + secret + "\n", "#cloud-config"},
		"packed and bad":      {zip("#cloud-config\n- " + secret + "\n"), "map"},
		"packed and cut":      {zip("#cloud-config\na: " + secret + "\n")[:20], "unpack"},
		"packed too much":     {zip("#cloud-config\n" + strings.Repeat("#"+secret+"\n", MaxFiles/8+1)), "16 MiB"},
		"long YAML":           {"#cloud-config\n" + strings.Repeat("#", maxYAML-13), "1 MiB"},
		"packed long YAML":    {zip("#cloud-config-archive\n[" + strings.Repeat("a,", maxYAML/2) + "]"), "1 MiB"},
	} {
		err := CheckUserData([]byte(c.data))
		must.Error(t, err, must.Sprint(name))
		must.StrNotContains(t, err.Error(), secret)
		must.StrContains(t, err.Error(), c.want, must.Sprint(name))
	}
}

// userDataTable has user data with the answer of CheckUserData. The script beside it,
// userdata.py, asks cloud-init the same.
//
//go:embed testdata/userdata.json
var userDataTable []byte

func TestCheckUserData_Table(t *testing.T) {
	ci.Parallel(t)
	var table []struct {
		Name, Data string
		Accepted   bool
		Line       int
	}
	must.NoError(t, json.Unmarshal(userDataTable, &table))
	must.Greater(t, 50, len(table))
	for _, c := range table {
		t.Run(c.Name, func(t *testing.T) {
			err := CheckUserData([]byte(c.Data))
			if c.Accepted {
				must.NoError(t, err)
				return
			}
			must.Error(t, err)
			t.Log(err)
			must.StrNotContains(t, err.Error(), "hunter2") // it is in the data
			if c.Line != 0 {
				must.StrContains(t, err.Error(), fmt.Sprintf(" line %d:", c.Line))
			}
		})
	}
}

func TestMetaData(t *testing.T) {
	ci.Parallel(t)
	for _, c := range []*Content{
		{InstanceID: "1234", Hostname: "yes"},
		{InstanceID: "12:30:45", Hostname: "a: b\nuser-data: c"},
		{InstanceID: "0x10", Hostname: "- 'x' \"y\" #z"},
		{InstanceID: `a\b`, Hostname: "tab\t é <&> \u2028 end"},
	} {
		data, err := metaData(c)
		must.NoError(t, err)
		var got map[string]any
		must.NoError(t, yaml.Unmarshal(data, &got))
		must.Eq(t, map[string]any{"instance-id": c.InstanceID, "local-hostname": c.Hostname}, got)
		got = nil
		must.NoError(t, json.Unmarshal(data, &got)) // cirros reads only this
		must.Eq(t, map[string]any{"instance-id": c.InstanceID, "local-hostname": c.Hostname}, got)
	}
}

func TestNetworkConfig(t *testing.T) {
	ci.Parallel(t)
	data, err := networkConfig([]CardConfig{
		{Name: "main", MAC: "52:54:00:12:34:56", Primary: true},
		{Name: "lan", MAC: "02-00-00-AB-CD-EF"},
	})
	must.NoError(t, err)
	// The quotes matter: without them the reader of cloud-init takes the first
	// address for a number to the base 60.
	must.Eq(t, `version: 2
ethernets:
    lan:
        match:
            macaddress: 02:00:00:ab:cd:ef
        set-name: lan
        dhcp4: true
        optional: true
    main:
        match:
            macaddress: "52:54:00:12:34:56"
        set-name: main
        dhcp4: true
`, string(data))

	// The router can be outside of all networks of the card, so it is on the link.
	data, err = networkConfig([]CardConfig{{Name: "main", MAC: "52:54:00:12:34:56", Primary: true,
		IPv6:        []netip.Prefix{netip.MustParsePrefix("2001:db8::5/64"), netip.MustParsePrefix("fd00::5/128")},
		IPv6Gateway: netip.MustParseAddr("fe80::1"),
	}})
	must.NoError(t, err)
	must.Eq(t, `version: 2
ethernets:
    main:
        match:
            macaddress: "52:54:00:12:34:56"
        set-name: main
        dhcp4: true
        accept-ra: false
        addresses:
            - 2001:db8::5/64
            - fd00::5/128
        routes:
            - to: ::/0
              via: fe80::1
              on-link: true
`, string(data))

	data, err = networkConfig([]CardConfig{{Name: "main", MAC: "02:00:00:00:00:02", Primary: true,
		IPv6: []netip.Prefix{netip.MustParsePrefix("2001:db8::5/64")}}})
	must.NoError(t, err)
	must.StrNotContains(t, string(data), "routes")

	data, err = networkConfig(nil)
	must.NoError(t, err)
	must.Eq(t, "version: 2\nethernets: {}\n", string(data))

	const mac, other = "02:00:00:00:00:02", "02:00:00:00:00:03"
	v6 := []netip.Prefix{netip.MustParsePrefix("2001:db8::5/64")}
	for name, cards := range map[string][]CardConfig{
		"no name":      {{MAC: mac}},
		"long name":    {{Name: "sixteen-letters-", MAC: mac}},
		"slash":        {{Name: "a/b", MAC: mac}},
		"space":        {{Name: "a b", MAC: mac}},
		"colon":        {{Name: "a:1", MAC: mac}},
		"dots":         {{Name: "..", MAC: mac}},
		"loopback":     {{Name: "lo", MAC: mac}},
		"no address":   {{Name: "a"}},
		"long address": {{Name: "a", MAC: "02:00:00:00:00:00:00:01"}},
		"same name":    {{Name: "a", MAC: mac}, {Name: "a", MAC: other}},
		"IPv4 as IPv6": {{Name: "a", MAC: mac, IPv6: []netip.Prefix{netip.MustParsePrefix("192.0.2.1/24")}}},
		"empty IPv6":   {{Name: "a", MAC: mac, IPv6: make([]netip.Prefix, 1)}},
		"zone":         {{Name: "a", MAC: mac, IPv6: v6, IPv6Gateway: netip.MustParseAddr("fe80::1%eth0")}},
		"IPv4 router":  {{Name: "a", MAC: mac, IPv6: v6, IPv6Gateway: netip.MustParseAddr("192.0.2.1")}},
		"only router":  {{Name: "a", MAC: mac, IPv6Gateway: netip.MustParseAddr("fe80::1")}},
		"same address": {{Name: "a", MAC: mac}, {Name: "b", MAC: strings.ReplaceAll(mac, ":", "-")}},
	} {
		_, err := networkConfig(cards)
		must.Error(t, err, must.Sprint(name))
	}
	_, err = networkConfig([]CardConfig{{Name: "fifteen-letters", MAC: mac}})
	must.NoError(t, err)
}

// shell returns a shell for the scripts of these tests. Each system has one but
// Windows, where git may bring it.
func shell(t *testing.T) string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	return sh
}

func TestEnv_Quoting(t *testing.T) {
	ci.Parallel(t)
	sh := shell(t)
	env := map[string]string{
		"QUOTE": "a'b", "QUOTES": "''", "DOUBLE": `a"b`, "DOLLAR": "$x $(id) `id` ${HOME}", "LINES": "one\ntwo\n\nend\n\n",
		"INJECT": "'; exit 7; '", "BACKSLASH": `\n \\ \`, "EMPTY": "", "DASH": "-n", "SPACES": "  a  b\t", "HASH": "#no",
		"UTF8": "ő", "CONTROL": "\x01\x1b\x7f", "SEPARATORS": "\u0085\u2028\ufeff", "_x1": "lower", "GLOB": "* ? ~ !!", "A": "A=B",
	}
	if runtime.GOOS != "windows" { // the shell of Git for Windows drops a carriage return
		env["RETURN"] = "a\rb\r"
	}
	dir := t.TempDir()
	must.NoError(t, os.WriteFile(filepath.Join(dir, "env"), envFile(env), 0o600))
	for name, want := range env {
		cmd := exec.Command(sh, "-c", `. ./env; printf %s "$`+name+`"`)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		must.NoError(t, err)
		must.Eq(t, want, string(out), must.Sprint(name))
	}
	must.Eq(t, "", LeftOut(env))
}

// The file of the environment is also for EnvironmentFile= of systemd. After a
// text in quotes it takes a second one, but no backslash before a quote.
func TestEnv_Format(t *testing.T) {
	ci.Parallel(t)
	must.Eq(t, "A='it'\"'\"'s'\nB=''\n", string(envFile(map[string]string{"B": "", "A": "it's"})))
	must.Eq(t, "", string(envFile(nil)))
}

func TestEnv_LeavesOut(t *testing.T) {
	ci.Parallel(t)
	longest := strings.Repeat("x", 128<<10-len("LONG=")-1)
	env := map[string]string{"GOOD": "1", "LONG": longest}
	bad := []string{"", "-n", "1a", "a b", "a-b", "a.b", "a;id", "a\nexit 7\nb", "a'b", "a=b", "é", "a\n"}
	// A shell stops at these, and the rest of the file is lost.
	bad = append(bad, "UID", "EUID", "PPID", "SHELLOPTS", "BASHOPTS", "BASH_VERSINFO")
	for _, name := range bad {
		env[name] = "x"
	}
	// And systemd does not take a file, or starts nothing with it, that has one of these.
	for name, value := range map[string]string{
		"ZERO": "a\x00b", "NO_UTF8": "a\xffb", "SURROGATE": "\xed\xa0\x80", "HALF": "\xc3", "LOnG": longest + "x",
		"NO_CHARACTER": "a\ufffe", "NO_CHARACTER_2": "\ufdd0", "NO_CHARACTER_3": "\U0010ffff",
	} {
		bad = append(bad, name)
		env[name] = value
	}
	for _, name := range bad {
		must.Eq(t, strconv.QuoteToASCII(name), LeftOut(map[string]string{name: env[name], "GOOD": "1"}))
	}
	must.Eq(t, "# Norca left out: "+LeftOut(env)+"\nGOOD='1'\nLONG='"+longest+"'\n", string(envFile(env)))
}

// A name is the choice of the user of the job. In the comment it must not become a line of
// its own, for a shell, for systemd or for a reader.
func TestEnv_LeftOutIsOneComment(t *testing.T) {
	ci.Parallel(t)
	sh := shell(t)
	for _, name := range []string{
		"a\nBAD=1\n", "a\r\nBAD=1", "a\rBAD=1", "a\u0085BAD=1", "a\u2028BAD=1", "a\x1b[2KBAD=1", "a\xffb", "a\ufffe", `a"`, `a\`,
		"a\\\nBAD=1", "'\nBAD=1\n'", "$(exit 3)", "`exit 3`", strings.Repeat("a ", 100_000),
	} {
		file := string(envFile(map[string]string{name: "s3cret", "GOOD": "1"}))
		comment, rest, _ := strings.Cut(file, "\n")
		must.Eq(t, "GOOD='1'\n", rest)
		must.True(t, strings.HasPrefix(comment, `# Norca left out: "`) && strings.HasSuffix(comment, `"`), must.Sprint(comment))
		must.Less(t, 1000, len(comment))
		must.StrNotContains(t, comment, "s3cret")
		for _, r := range comment {
			must.True(t, strconv.IsPrint(r), must.Sprintf("%q", comment))
		}
		dir := t.TempDir()
		must.NoError(t, os.WriteFile(filepath.Join(dir, "env"), []byte(file), 0o600))
		cmd := exec.Command(sh, "-c", `. ./env; printf %s "$GOOD$BAD"`)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		must.NoError(t, err)
		must.Eq(t, "1", string(out))
	}
}

// The comment stays short, however many variables the task has.
func TestEnv_CommentIsShort(t *testing.T) {
	ci.Parallel(t)
	env := map[string]string{"GOOD": "1", "A-" + strings.Repeat("\u00e9", 1000): "a"}
	for i := range 100 {
		env[fmt.Sprintf("B-%03d", i)] = "b"
	}
	comment, rest, _ := strings.Cut(string(envFile(env)), "\n")
	must.Eq(t, "GOOD='1'\n", rest)
	must.Eq(t, `# Norca left out: "A-`+strings.Repeat(`\u00e9`, 31)+`...", "B-000", "B-001", "B-002", "B-003", "B-004", `+
		`"B-005", "B-006", "B-007", "B-008" and 91 more`, comment)
	delete(env, "B-099")
	for i := range 90 {
		delete(env, fmt.Sprintf("B-%03d", i))
	}
	must.StrHasSuffix(t, `"B-098"`, LeftOut(env)) // ten are named, and there are no more
}

func TestVendorData_HasNoWriteFilesNorRuncmd(t *testing.T) {
	ci.Parallel(t)
	script := string(bootScript(GuestDir, "/run"))
	must.StrHasPrefix(t, "#cloud-boothook\n#!/bin/sh\n", script)
	must.StrNotContains(t, script, "write_files")
	must.StrNotContains(t, script, "runcmd")
	must.StrNotContains(t, script, "\r")
	must.StrNotContains(t, strings.ToLower(script), "mime-version:")
	must.RegexMatch(t, regexp.MustCompile(`^[\n -~]+$`), script)
	must.StrContains(t, script, "LABEL=cidata")
	must.StrContains(t, script, "ro,")
}

// guest is a directory in the place of a guest: with /etc/norca, /run, a program
// "mount" that puts the files of the seed disk into the directory, and "umount"
// that takes them away.
type guest struct{ dir, disk string }

func newGuest(t *testing.T) *guest {
	t.Helper()
	g := &guest{dir: t.TempDir()}
	g.disk = filepath.Join(g.dir, "disk")
	for _, d := range []string{"disk", "bin", "run", "etc/norca/local"} {
		must.NoError(t, os.MkdirAll(filepath.Join(g.dir, d), 0o755))
	}
	for name, data := range map[string]string{
		"etc/norca/local/old": "old", "etc/norca/env": "OLD='1'\n",
		"bin/mount":  "#!/bin/sh\nfor to; do :; done\ncase \"$*\" in *'LABEL=cidata'*) cp disk/* \"$to\";; *) exit 32;; esac\n",
		"bin/umount": "#!/bin/sh\nfor from; do :; done\nrm -f \"$from\"/*\n",
	} {
		must.NoError(t, os.WriteFile(filepath.Join(g.dir, filepath.FromSlash(name)), []byte(data), 0o755))
	}
	return g
}

func (g *guest) boot(t *testing.T) ([]byte, error) {
	t.Helper()
	// cloud-init takes off its own first line.
	script := strings.TrimPrefix(string(bootScript("etc/norca", "run")), "#cloud-boothook\n")
	cmd := exec.Command(shell(t), "-c", `PATH="$PWD/bin:$PATH"; `+script)
	cmd.Dir = g.dir
	return cmd.CombinedOutput()
}

func (g *guest) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(g.dir, "etc", "norca", filepath.FromSlash(name)))
	must.NoError(t, err)
	return string(b)
}

func TestBootScript(t *testing.T) {
	ci.Parallel(t)
	g := newGuest(t)
	c := content()
	c.Env["TEXT"] = "it's\ntwo"
	names := []string{"local/-rf", "local/--help", "local/it's", "local/a b", "local/$(id)", "local/" + strings.Repeat("long/", 40) + "end"}
	if runtime.GOOS != "windows" {
		names = append(names, "local/line\nbreak", `local/"q"`, `local/back\slash`, "local/*", "local/k\xe9")
	}
	for _, name := range names {
		c.Files = append(c.Files, File{Path: name, Mode: 0o640, Data: []byte(name)})
	}
	for range 2 { // each start does the same
		must.NoError(t, os.WriteFile(filepath.Join(g.disk, "norca.tar"), readISO(t, write(t, c)).data(t, "norca.tar"), 0o600))
		out, err := g.boot(t)
		must.NoError(t, err, must.Sprint(string(out)))
		must.Eq(t, "", string(out))
		for _, f := range c.Files {
			if f.Mode.IsRegular() {
				must.Eq(t, string(f.Data), g.read(t, f.Path))
			}
		}
		must.Eq(t, string(envFile(c.Env)), g.read(t, "env"))
		must.DirExists(t, filepath.Join(g.dir, "etc", "norca", "local", "spool"))
		must.FileNotExists(t, filepath.Join(g.dir, "etc", "norca", "local", "old"))
		if runtime.GOOS != "windows" {
			for name, mode := range map[string]os.FileMode{"": 0o755, "env": 0o600, "local": 0o755, "local/-rf": 0o640, "secrets": 0o700, "secrets/token": 0o400} {
				fi, err := os.Stat(filepath.Join(g.dir, "etc", "norca", name))
				must.NoError(t, err)
				must.Eq(t, mode, fi.Mode().Perm(), must.Sprint(name))
			}
		}
		g.clean(t)
		c.Files = c.Files[1:] // a file that is gone at the next start
	}
	must.FileNotExists(t, filepath.Join(g.dir, "etc", "norca", "local", "app", "run.sh"))
}

// A guest can lose its power in the middle of the script, before or after the old
// directory goes away. The next start finds the rest of it.
func TestBootScript_AfterAStop(t *testing.T) {
	ci.Parallel(t)
	for name, there := range map[string][]string{
		"before the change": {"norca", "norca.new"},
		"in the change":     {"norca.new", "norca.old"},
		"after the change":  {"norca", "norca.old"},
		"something else":    {"norca", "norca.old/norca"},
		"nothing yet":       {},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGuest(t)
			must.NoError(t, os.RemoveAll(filepath.Join(g.dir, "etc", "norca")))
			for _, d := range there {
				must.NoError(t, os.MkdirAll(filepath.Join(g.dir, "etc", d, "local"), 0o755))
				must.NoError(t, os.WriteFile(filepath.Join(g.dir, "etc", d, "local", "old"), nil, 0o600))
			}
			must.NoError(t, os.WriteFile(filepath.Join(g.disk, "norca.tar"), readISO(t, write(t, content())).data(t, "norca.tar"), 0o600))
			out, err := g.boot(t)
			must.NoError(t, err, must.Sprint(string(out)))
			must.Eq(t, "a = 1\n", g.read(t, "local/app.conf"))
			must.FileNotExists(t, filepath.Join(g.dir, "etc", "norca", "local", "old"))
			g.clean(t)
		})
	}
}

// The guest stopped near the changes of names, and now the disk cannot be read. The
// guest has the files of the last whole directory.
func TestBootScript_AfterAStopWithoutDisk(t *testing.T) {
	ci.Parallel(t)
	for name, there := range map[string][]string{
		"in the change":    {"norca.new", "norca.old"},
		"after the change": {"norca", "norca.old"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGuest(t)
			etc := filepath.Join(g.dir, "etc")
			must.NoError(t, os.RemoveAll(filepath.Join(etc, "norca")))
			for _, d := range there {
				must.NoError(t, os.Mkdir(filepath.Join(etc, d), 0o755))
				must.NoError(t, os.WriteFile(filepath.Join(etc, d, "env"), []byte(d), 0o600))
			}
			must.NoError(t, os.WriteFile(filepath.Join(g.dir, "bin", "mount"), []byte("#!/bin/sh\nexit 32\n"), 0o755))
			_, err := g.boot(t)
			must.Error(t, err)
			want := "norca"
			if there[0] != "norca" {
				want = "norca.old"
			}
			must.Eq(t, want, g.read(t, "env"))
			must.FileNotExists(t, filepath.Join(etc, "norca", "norca.old"))
			run, err := os.ReadDir(filepath.Join(g.dir, "run"))
			must.NoError(t, err)
			must.SliceEmpty(t, run)
		})
	}
}

// clean checks that nothing is left beside the directory.
func (g *guest) clean(t *testing.T) {
	t.Helper()
	for dir, want := range map[string]int{"run": 0, "etc": 1} {
		entries, err := os.ReadDir(filepath.Join(g.dir, dir))
		must.NoError(t, err)
		must.Len(t, want, entries, must.Sprint(entries))
	}
}

// When the disk cannot be read, the script says so with its exit code, and what
// the last start wrote stays.
func TestBootScript_Fails(t *testing.T) {
	ci.Parallel(t)
	for name, spoil := range map[string]func(*testing.T, *guest){
		"no disk": func(t *testing.T, g *guest) {
			must.NoError(t, os.WriteFile(filepath.Join(g.dir, "bin", "mount"), []byte("#!/bin/sh\nexit 32\n"), 0o755))
		},
		"no tar": func(*testing.T, *guest) {},
		"bad tar": func(t *testing.T, g *guest) {
			must.NoError(t, os.WriteFile(filepath.Join(g.disk, "norca.tar"), bytes.Repeat([]byte("x"), 2048), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGuest(t)
			spoil(t, g)
			_, err := g.boot(t)
			must.Error(t, err)
			must.Eq(t, "old", g.read(t, "local/old"))
			must.Eq(t, "OLD='1'\n", g.read(t, "env"))
			entries, err := os.ReadDir(filepath.Join(g.dir, "run"))
			must.NoError(t, err)
			must.SliceEmpty(t, entries)
		})
	}
}
