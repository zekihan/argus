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
	i.unknown = unknownFields(original, objectFields(known))
	return nil
}

func (i *Incident) document() (json.RawMessage, error) {
	raw, err := json.Marshal(i)
	if err != nil || len(i.unknown) == 0 {
		return raw, err
	}
	fields := objectFields(raw)
	applyUnknown(fields, i.unknown)
	return json.Marshal(fields)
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
