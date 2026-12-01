package alert

import (
	"encoding/json"
)

type documentFields map[string]json.RawMessage

func (i *Incident) load(raw json.RawMessage) error {
	if err := json.Unmarshal(raw, i); err != nil {
		return err
	}
	var original documentFields
	if err := json.Unmarshal(raw, &original); err != nil {
		return err
	}
	known, err := json.Marshal(i)
	if err != nil {
		return err
	}
	fields := objectFields(known)
	i.unknown = unknownFields(original, fields)
	delete(i.unknown, "failures")
	return i.loadUnknownFailures(original["failures"], fields["failures"])
}

func (i *Incident) document() (json.RawMessage, error) {
	raw, err := json.Marshal(i)
	if err != nil || len(i.unknown)+len(i.unknownFailures) == 0 {
		return raw, err
	}
	fields := objectFields(raw)
	applyUnknown(fields, i.unknown)
	if err := i.applyUnknownFailures(fields); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

func (i *Incident) loadUnknownFailures(original, known json.RawMessage) error {
	if len(known) == 0 {
		return nil
	}
	var old, current []json.RawMessage
	if err := json.Unmarshal(original, &old); err != nil {
		return err
	}
	if err := json.Unmarshal(known, &current); err != nil {
		return err
	}
	// Match by the known failure, so fields follow the item if the array changes order.
	for index, raw := range current[:min(len(old), len(current))] {
		extra := unknownFields(objectFields(old[index]), objectFields(raw))
		if len(extra) != 0 {
			if i.unknownFailures == nil {
				i.unknownFailures = make(map[string]map[string]any)
			}
			i.unknownFailures[string(raw)] = extra
		}
	}
	return nil
}

func (i *Incident) applyUnknownFailures(fields documentFields) error {
	if len(i.unknownFailures) == 0 {
		return nil
	}
	var failures []json.RawMessage
	if err := json.Unmarshal(fields["failures"], &failures); err != nil {
		return err
	}
	for index, raw := range failures {
		if extra := i.unknownFailures[string(raw)]; len(extra) != 0 {
			failure := objectFields(raw)
			applyUnknown(failure, extra)
			encoded, err := json.Marshal(failure)
			if err != nil {
				return err
			}
			failures[index] = encoded
		}
	}
	encoded, err := json.Marshal(failures)
	fields["failures"] = encoded
	return err
}

func (i *Incident) pruneUnknownFailures() {
	if len(i.unknownFailures) == 0 {
		return
	}
	current := make(map[string]map[string]any, len(i.unknownFailures))
	for _, failure := range i.Failures {
		raw, err := json.Marshal(failure)
		if err != nil {
			panic("invalid internal incident failure")
		}
		key := string(raw)
		if extra := i.unknownFailures[key]; len(extra) != 0 {
			current[key] = extra
		}
	}
	i.unknownFailures = current
}

func objectFields(raw json.RawMessage) documentFields {
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var fields documentFields
	// Both stored and newly encoded objects have already been validated.
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

func unknownFields(original, known documentFields) map[string]any {
	unknown := make(map[string]any)
	for name, raw := range original {
		value, present := known[name]
		if !present {
			unknown[name] = raw
		} else if children := objectFields(value); children != nil {
			if extra := unknownFields(objectFields(raw), children); len(extra) > 0 {
				unknown[name] = extra
			}
		}
	}
	return unknown
}

func applyUnknown(fields documentFields, unknown map[string]any) {
	for name, extra := range unknown {
		switch value := extra.(type) {
		case json.RawMessage:
			if _, exists := fields[name]; !exists {
				fields[name] = value
			}
		case map[string]any:
			if children := objectFields(fields[name]); children != nil {
				applyUnknown(children, value)
				encoded, err := json.Marshal(children)
				if err != nil {
					panic("invalid preserved incident fields")
				}
				fields[name] = encoded
			}
		}
	}
}
