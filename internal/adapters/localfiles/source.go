package localfiles

// SourceID identifies this adapter to the chassis source cluster, which
// lights its INPUT lamp for a local file.
func (a *Adapter) SourceID() string { return a.Name() }

// Configured reports whether the operator has this adapter switched on.
func (a *Adapter) Configured() bool { return a.IsEnabled() }
