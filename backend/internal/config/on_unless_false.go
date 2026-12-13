package config

import "strconv"

// OnUnlessFalse is a switch that is on when its variable is unset or empty. Not a *bool,
// which cleanenv can't read (a set variable stopped the start), nor a struct, which it
// skips.
type OnUnlessFalse string

func (o OnUnlessFalse) On() bool {
	on, err := strconv.ParseBool(string(o))
	return err != nil || on
}

// SetValue is cleanenv's Setter.
func (o *OnUnlessFalse) SetValue(value string) error {
	if value != "" {
		if _, err := strconv.ParseBool(value); err != nil {
			return err
		}
	}
	*o = OnUnlessFalse(value)
	return nil
}
