package core

// PublicActivity is an allowlisted execution receipt, separate from raw tool
// arguments/results and model reasoning. Adapters supply it only from typed
// runtime events, never by interpreting command text or user intent.
type PublicActivity struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
	URL    string `json:"url,omitempty"`
	// Query is the decoded search text of a search action; Label names the
	// operation category of a non-web step. Neither carries command text.
	Query string `json:"query,omitempty"`
	Label string `json:"label,omitempty"`
	// A surface_step is one step of a browser or Mac app the Agent drives. Title is
	// the model's own short description of the step; Action the operation; Surface
	// one of builtin, chrome, cloud or app; SurfaceKey groups the steps of one
	// browser or app and SurfaceName names an app. Shot references a screenshot
	// taken right after the step ("local:<id>" stays on this Mac, "cloud:<id>" is
	// served by Portal); the bytes never travel in the activity.
	Title       string `json:"title,omitempty"`
	Action      string `json:"action,omitempty"`
	Surface     string `json:"surface,omitempty"`
	SurfaceKey  string `json:"surfaceKey,omitempty"`
	SurfaceName string `json:"surfaceName,omitempty"`
	Shot        string `json:"shot,omitempty"`
}
