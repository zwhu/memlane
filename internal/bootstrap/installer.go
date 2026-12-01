package bootstrap

import "github.com/zwhu/memlane/kit/aiinstaller"

type Status = aiinstaller.Status
type Requirement = aiinstaller.ComponentSpec

const (
	Available    = aiinstaller.Available
	Missing      = aiinstaller.Missing
	Incompatible = aiinstaller.Incompatible
	Installing   = aiinstaller.Installing
	Failed       = aiinstaller.Failed
	Cancelled    = aiinstaller.Cancelled
	Ready        = aiinstaller.Ready
)

type Observation struct {
	Status  Status `json:"status"`
	Path    string `json:"path,omitempty"`
	Version string `json:"version,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// Fingerprint binds approval to the selected external dependencies too.
	Fingerprint      string `json:"fingerprint,omitempty"`
	transientTimeout bool
}

type Item struct {
	Requirement Requirement `json:"requirement"`
	Observation Observation `json:"observation"`
}

type Plan struct {
	Items []Item `json:"items"`
}

func (p Plan) Digest() string { return p.toInstallerPlan().Digest() }
func (p Plan) Complete() bool { return p.toInstallerPlan().Complete() }

func (item Item) toInstallerItem() aiinstaller.Item {
	o := item.Observation
	return aiinstaller.Item{Requirement: item.Requirement, Observation: aiinstaller.Observation{
		Status: o.Status, Path: o.Path, Version: o.Version, Reason: o.Reason,
		Fingerprint: o.Fingerprint, TransientTimeout: o.transientTimeout,
	}}
}

func (p Plan) toInstallerPlan() aiinstaller.Plan {
	var out aiinstaller.Plan
	if p.Items != nil {
		out.Items = make([]aiinstaller.Item, len(p.Items))
		for index, item := range p.Items {
			out.Items[index] = item.toInstallerItem()
		}
	}
	return out
}

var ErrPreparationBusy = aiinstaller.ErrPreparationBusy

type Installer struct{ Root string }

func (i Installer) withLock(fn func() error) error {
	return (aiinstaller.Installer{Root: i.Root}).WithLock(fn)
}

func prepareInstallationDir(root string) error { return aiinstaller.PreparePrivateDir(root) }
