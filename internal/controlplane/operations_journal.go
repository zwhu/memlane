package controlplane

import "crypto/rand"

type UIOperation struct {
	Operation string `json:"operation_id"`
	Kind      string `json:"kind"`
	Profile   string `json:"profile_id"`
	Revision  int64  `json:"profile_revision,omitempty"`
}

func NewUIOperationID() string  { return "ui-" + rand.Text() }
func NewCLIOperationID() string { return "ui-cli-" + rand.Text() }
