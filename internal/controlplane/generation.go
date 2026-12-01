package controlplane

import "encoding/json"

func (g *GenerationDirectory) UnmarshalJSON(data []byte) error {
	type directory GenerationDirectory
	var result GenerationDirectory
	envelope := struct {
		*directory
		State *struct {
			Revision        int64  `json:"revision"`
			ActiveProfileID string `json:"active_profile_id"`
			ActiveRevision  int64  `json:"active_revision"`
			NextProfileID   string `json:"next_profile_id"`
			NextRevision    int64  `json:"next_revision"`
			StartupError    string `json:"startup_error"`
		} `json:"state"`
		Profiles json.RawMessage `json:"profiles"`
	}{directory: (*directory)(&result)}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	if envelope.State == nil {
		if len(envelope.Profiles) > 0 {
			if err := json.Unmarshal(envelope.Profiles, &result.Profiles); err != nil {
				return err
			}
		}
	} else {
		var profiles []struct {
			GenerationProfile
			ID       string `json:"profile_id"`
			Revision int64  `json:"revision"`
			Digest   string `json:"digest"`
			Removed  bool   `json:"removed"`
		}
		if err := json.Unmarshal(envelope.Profiles, &profiles); err != nil {
			return err
		}
		result.Profiles = make(map[string][]GenerationRow)
		for _, p := range profiles {
			if !p.Removed {
				result.Profiles[p.ID] = append(result.Profiles[p.ID], GenerationRow{Revision: p.Revision, Digest: p.Digest, Profile: p.GenerationProfile})
			}
		}
		state := envelope.State
		result.Revision, result.StartupError = state.Revision, state.StartupError
		if state.ActiveProfileID != "" && state.ActiveRevision > 0 {
			result.Active = &GenerationRef{ID: state.ActiveProfileID, Revision: state.ActiveRevision}
		}
		if state.NextProfileID != "" && state.NextRevision > 0 {
			result.Next = &GenerationRef{ID: state.NextProfileID, Revision: state.NextRevision}
		}
	}
	*g = result
	return nil
}
