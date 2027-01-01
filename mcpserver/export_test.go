package mcpserver

// Money is money.
var Money = money

// LeftOut is leftOut: the covering tool, or "" for none, by operationId.
func LeftOut() map[string]string {
	out := map[string]string{}
	for id, e := range leftOut {
		out[id] = e.tool
	}
	return out
}
