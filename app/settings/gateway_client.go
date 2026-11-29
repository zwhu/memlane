package settings

import "github.com/zwhu/memlane/app/api"

func newAppAPIClient(control ProjectControlClient) (*api.Client, error) {
	return api.NewClient(api.Config{
		BaseURL: control.Config.URL, ManagementTokenFile: control.Config.ManagementTokenFile,
		HTTPClient: control.HTTP,
	})
}
