package settings

const runtimeStartupStopped = "已停止等待，可以重新检查后台服务。"

func (a *Controller) continueEnvironment() {
	s := &a.environment
	if a.canEnterConnectionStep() {
		a.setInitialStep(2)
		return
	}
	if a.config.FirstInstall != nil && (s.ownerInspecting || !s.OwnerStatusChecked || s.OwnerStatus == nil) {
		s.onboardingStartRequested = true
		a.InspectOwnerRuntimeStatusAsync()
		return
	}
	a.beginFirstRuntime(2)
}
