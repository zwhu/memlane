package domain

type ExtractionReminder struct {
	Fingerprint string `json:"fingerprint"`
	Count       int    `json:"count"`
	Interrupted int    `json:"interrupted"`
	Archived    int    `json:"archived"`
}
