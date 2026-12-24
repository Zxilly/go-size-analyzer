//go:build js && wasm

package entity

func (s *Symbol) MarshalJavaScript() any {
	value := map[string]any{
		"name": s.Name,
		"addr": s.Addr,
		"size": s.Size,
		"type": s.Type,
	}
	if s.Boundary != "" {
		value["boundary"] = s.Boundary
	}
	return value
}
