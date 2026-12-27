package packets

// Kind is the normalized work item kind.
type Kind string

const (
	KindBounty          Kind = "bounty"
	KindRFQ             Kind = "rfq"
	KindRFP             Kind = "rfp"
	KindPrivateSecurity Kind = "private_security"
)

// Visibility is the normalized visibility intent for a packet.
type Visibility string

const (
	VisibilityDraft    Visibility = "draft"
	VisibilityPrivate  Visibility = "private"
	VisibilityPublic   Visibility = "public"
	VisibilityArchived Visibility = "archived"
)

// DraftInput represents raw intake from the draft form.
type DraftInput struct {
	Title              string
	Kind               string
	Scope              string
	Deliverables       string
	AcceptanceCriteria string
	RewardModel        string
	Visibility         string
}

// NormalizedPacket is the deterministic packet shape used for preview/versioning.
//
// The JSON tags are load-bearing three ways: this struct is the canonical
// serialization hashed into exact_hash, it is what lands in work_versions.packet,
// and the SQL projections read it by snake_case key (`packet->>'title'`).
// Without the tags it marshalled as PascalCase, so the generated search_vector
// was built from keys no query ever read and /search matched nothing.
type NormalizedPacket struct {
	Title              string     `json:"title"`
	Kind               Kind       `json:"kind"`
	Scope              []string   `json:"scope"`
	Deliverables       []string   `json:"deliverables"`
	AcceptanceCriteria []string   `json:"acceptance_criteria"`
	RewardModel        string     `json:"reward_model"`
	Visibility         Visibility `json:"visibility"`
}
