package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	noindex       = "  <meta name=\"robots\" content=\"noindex\">\n"
	smallLink     = `<a class="pill pill-small" href="#download">内测</a>`
	heroLink      = `<a class="pill" href="#download">查看内测信息</a>`
	releaseStatus = `<p class="release-status">内测安装包待发布</p>`
	checksumName  = "SHA256SUMS.txt"
)

var repositoryPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

type releaseOptions struct {
	output, tag, assets, repository string
	help                            bool
}

func parseReleaseOptions(args []string) (releaseOptions, error) {
	opts := releaseOptions{repository: "zwhu/memlane"}
	outputError := fmt.Errorf("expected exactly one output path")
	targets := map[string]*string{"--tag": &opts.tag, "--assets": &opts.assets, "--repository": &opts.repository}
	parseFlags := true
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if parseFlags {
			switch arg {
			case "-h", "--help":
				opts.help = true
				return opts, nil
			case "--":
				parseFlags = false
				continue
			}
			name, value, assigned := strings.Cut(arg, "=")
			if target := targets[name]; target != nil {
				if !assigned {
					if i+1 == len(args) || strings.HasPrefix(args[i+1], "--") || args[i+1] == "-h" {
						return opts, fmt.Errorf("%s requires a value", name)
					}
					i++
					value = args[i]
				}
				*target = value
				continue
			}
			if strings.HasPrefix(arg, "-") && arg != "-" {
				return opts, fmt.Errorf("unknown option %q", arg)
			}
		}
		if opts.output != "" || arg == "" {
			return opts, outputError
		}
		opts.output = arg
	}
	if opts.output == "" {
		return opts, outputError
	}
	if (opts.tag != "") != (opts.assets != "") {
		return opts, fmt.Errorf("--tag and --assets must be supplied together")
	}
	return opts, nil
}

func prepareReleaseSite(args []string) int {
	return runPrepareReleaseSite(findReleaseRoot(true, false), args, os.Stderr)
}

func runPrepareReleaseSite(root string, args []string, stderr io.Writer) int {
	report := func(code int, err error) int {
		fmt.Fprintf(stderr, "prepare-release-site: %v\n", err)
		return code
	}
	opts, err := parseReleaseOptions(args)
	if err != nil {
		return report(2, err)
	}
	if opts.help {
		fmt.Fprintln(os.Stdout, "usage: prepare-release-site output [--tag TAG --assets DIR] [--repository OWNER/REPO]")
		return 0
	}
	if root == "" {
		return report(1, fmt.Errorf("could not find repository root"))
	}
	source := filepath.Join(root, "web", "website")
	data, err := os.ReadFile(filepath.Join(source, "index.html"))
	if err != nil {
		return report(1, err)
	}
	html := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	replacements := [][2]string{{noindex, ""}}
	if opts.tag != "" {
		var version struct{ Version *string }
		if err := readJSON(filepath.Join(root, "mygo.json"), &version); err != nil {
			return report(1, err)
		}
		owner, repo, _ := strings.Cut(opts.repository, "/")
		if version.Version == nil || opts.tag != "v"+*version.Version || !repositoryPattern.MatchString(opts.repository) ||
			owner == "." || owner == ".." || repo == "." || repo == ".." {
			return report(2, fmt.Errorf("release tag or GitHub repository does not match the website"))
		}
		dmgName := "Memlane-" + *version.Version + "-arm64.dmg"
		digest, err := sha256File(filepath.Join(opts.assets, dmgName))
		if err != nil {
			return report(1, err)
		}
		checksum, err := os.ReadFile(filepath.Join(opts.assets, checksumName))
		if err != nil {
			return report(1, err)
		}
		fields := strings.Fields(string(checksum))
		if len(fields) != 2 || fields[0] != digest || fields[1] != dmgName {
			return report(2, fmt.Errorf("SHA256SUMS.txt does not match the arm64 DMG"))
		}
		prefix := "https://github.com/" + opts.repository + "/releases/download/" + opts.tag
		replacements = append(replacements,
			[2]string{smallLink, `<a class="pill pill-small" href="#download">下载</a>`},
			[2]string{heroLink, fmt.Sprintf(`<a class="pill" href="%s/%s">下载 macOS 内测版</a>`, prefix, dmgName)},
			[2]string{releaseStatus, fmt.Sprintf(`<p class="release-status"><a class="pill" href="%s/%s">下载 %s</a></p>
      <p><a class="text-link" href="%s/%s">SHA256 校验文件</a></p>`, prefix, dmgName, opts.tag, prefix, checksumName)},
		)
	}
	for _, replacement := range replacements {
		if strings.Count(html, replacement[0]) != 1 {
			return report(2, fmt.Errorf("expected exactly one website release placeholder"))
		}
		html = strings.Replace(html, replacement[0], replacement[1], 1)
	}
	if err := prepareOutputParent(source, opts.output); err != nil {
		return report(1, err)
	}
	if err := copyReleaseSite(source, opts.output, html, true); err != nil {
		return report(1, err)
	}
	return 0
}

func prepareOutputParent(source, output string) error {
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	parent, err := filepath.Abs(filepath.Dir(output))
	if err != nil {
		return err
	}
	resolved, _, err := resolvePrefix(parent, false)
	if err != nil {
		return err
	}
	if pathContains(source, resolved) {
		return fmt.Errorf("output must be outside the source website")
	}
	return os.MkdirAll(parent, 0755)
}

func copyReleaseSite(source, output, html string, root bool) error {
	info, err := os.Lstat(source)
	if err != nil {
		return err
	}
	mode := info.Mode()
	if !mode.IsDir() {
		return fmt.Errorf("expected a website directory: %s", source)
	}
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	if err := os.Mkdir(output, 0700); err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		from, to := filepath.Join(source, name), filepath.Join(output, name)
		if entry.IsDir() {
			err = copyReleaseSite(from, to, html, false)
		} else {
			var content io.Reader
			if root && name == "index.html" && entry.Type().IsRegular() {
				content = strings.NewReader(html)
			}
			err = copyReleaseFile(from, to, entry, content)
		}
		if err != nil {
			return err
		}
	}
	return os.Chmod(output, mode)
}

func copyReleaseFile(from, to string, entry os.DirEntry, content io.Reader) error {
	if !entry.Type().IsRegular() {
		return fmt.Errorf("unsupported website entry: %s", from)
	}
	if content == nil {
		file, err := os.Open(from)
		if err != nil {
			return err
		}
		defer file.Close()
		content = file
	}
	info, err := entry.Info()
	if err != nil {
		return err
	}
	file, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(file, content)
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(to, info.Mode())
}
