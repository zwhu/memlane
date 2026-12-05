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

type Observation = aiinstaller.Observation
type Item = aiinstaller.Item
type Plan = aiinstaller.Plan

var ErrPreparationBusy = aiinstaller.ErrPreparationBusy
