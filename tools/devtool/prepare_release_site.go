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
	options := true
	for len(args) > 0 {
		arg, rest := args[0], args[1:]
		name, value, assigned := strings.Cut(arg, "=")
		args = rest
		switch {
		case options && (arg == "-h" || arg == "--help"):
			opts.help = true
			return opts, nil
		case options && arg == "--":
			options = false
		case options && targets[name] != nil:
			if !assigned {
				if len(args) == 0 || strings.HasPrefix(args[0], "--") || args[0] == "-h" {
					return opts, fmt.Errorf("%s requires a value", name)
				}
				value, args = args[0], args[1:]
			}
			*targets[name] = value
		case options && strings.HasPrefix(arg, "-") && arg != "-":
			return opts, fmt.Errorf("unknown option %q", arg)
		case opts.output != "" || arg == "":
			return opts, outputError
		default:
			opts.output = arg
		}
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
		if err == nil {
			return 0
		}
		return printError(stderr, code, fmt.Errorf("prepare-release-site: %v", err))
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
	html := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(data))
	replacements := [][2]string{{noindex, ""}}
	if opts.tag != "" {
		var version struct{ Version *string }
		if _, err := readJSON(filepath.Join(root, "mygo.json"), &version); err != nil {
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
	return report(1, copyReleaseSite(source, opts.output, html))
}

func prepareOutputParent(source, output string) error {
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	parent := filepath.Dir(output)
	resolved, err := resolvePrefix(parent, false)
	if err != nil {
		return err
	}
	if pathContains(source, resolved) {
		return fmt.Errorf("output must be outside the source website")
	}
	return os.MkdirAll(parent, 0755)
}

func copyReleaseSite(source, output, html string) error {
	if info, err := os.Lstat(source); err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("expected a website directory: %s", source)
	}
	return (treeCopy{preserveMode: true, replace: filepath.Join(source, "index.html"), content: strings.NewReader(html)}).copy(source, output)
}
