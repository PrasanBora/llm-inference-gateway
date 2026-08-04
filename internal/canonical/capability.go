package canonical

// Capability is a declared property of a concrete (provider, model) pair
// (06-provider-abstraction §3).
//
// A declared capability is a PROMISE the translate methods keep. Overstating
// support is the one thing an adapter must never do: routing filters candidates
// on these declarations, so a false declaration produces a request routed to a
// target that cannot serve it — surfacing as an opaque vendor error at the
// worst possible moment.
//
// This is an OPEN enumeration: adding a capability is a non-breaking additive
// change (05 §9.2), unlike FinishReason and error Code which are closed.
type Capability string

const (
	// CapStreaming — incremental token delivery (10-streaming).
	CapStreaming Capability = "streaming"

	// CapTools — function/tool calling.
	CapTools Capability = "tools"

	// CapParallelToolCalls — more than one tool call per assistant turn.
	CapParallelToolCalls Capability = "parallel_tool_calls"

	// CapJSONMode — constrained JSON-object output.
	CapJSONMode Capability = "json_mode"

	// CapJSONSchema — strict schema-constrained output.
	CapJSONSchema Capability = "json_schema"

	// CapVision — image input.
	CapVision Capability = "vision"

	// CapAudioInput — audio input.
	CapAudioInput Capability = "audio_input"

	// CapSeed — best-effort determinism via a seed.
	CapSeed Capability = "seed"

	// CapPromptCaching — provider-side prompt caching.
	CapPromptCaching Capability = "prompt_caching"

	// CapLogprobs — token log-probabilities.
	CapLogprobs Capability = "logprobs"

	// CapSamplingParams — accepts temperature / top_p.
	//
	// This is not a hypothetical axis of heterogeneity. Several current frontier
	// models REJECT these parameters outright rather than ignoring them, so an
	// adapter that forwards a caller's temperature to such a model turns a
	// working request into a hard 400. Declaring it as a capability lets the
	// gateway apply its stated policy for an unsupported generation parameter
	// (05 §5.1): return capability_unsupported rather than dropping it silently,
	// because a silently-ignored temperature changes the answer the caller gets
	// without telling them.
	CapSamplingParams Capability = "sampling_params"

	// CapPenalties is frequency_penalty / presence_penalty support.
	//
	// SEPARATE from CapSamplingParams, because the two do not travel together:
	// Gemini accepts temperature and top_p and has no penalty parameters at all,
	// while Anthropic rejects both groups. Folding them into one capability
	// would make a request that sets only temperature unroutable to Gemini,
	// which can serve it perfectly well.
	//
	// It exists at all because 05 §1.1 principle 3 makes silent parameter loss
	// the one thing this abstraction may never do: "silent capability loss is
	// the single most dangerous failure mode an abstraction layer can have."
	// Without a capability to declare, a penalty simply vanished on two of three
	// adapters, and the caller received a plausible answer generated under
	// settings they did not ask for.
	CapPenalties Capability = "penalties"
)

// SystemPromptStyle records how a provider represents the system prompt
// (06 §3, §5). The adapter absorbs the difference; the caller always sends a
// system-role message.
type SystemPromptStyle string

const (
	// SystemAsMessageRole — the system prompt is a message with role "system".
	SystemAsMessageRole SystemPromptStyle = "message_role"

	// SystemAsTopLevelParam — the system prompt is a separate top-level request
	// field, so the adapter must lift it out of the message list.
	SystemAsTopLevelParam SystemPromptStyle = "top_level_param"

	// SystemAsInstruction — the system prompt is a distinct instruction object.
	SystemAsInstruction SystemPromptStyle = "system_instruction"
)

// ModelCapabilities is a concrete model's full declaration, as registered by its
// adapter (06 §3). The routing engine consumes this to build the capable set
// before ranking (08-routing-engine §2).
type ModelCapabilities struct {
	// Provider and Model identify the concrete target. These are the only
	// vendor-shaped strings in the canonical package, and they are opaque
	// identifiers — nothing branches on their value outside routing and
	// telemetry.
	Provider string
	Model    string

	Capabilities map[Capability]bool

	SystemPromptStyle SystemPromptStyle
	MaxContextTokens  int
	MaxOutputTokens   int
	MaxStopSequences  int
}

// Has reports whether the model declares the capability.
func (mc ModelCapabilities) Has(c Capability) bool {
	return mc.Capabilities[c]
}

// List returns the declared capabilities in a stable order suitable for the
// /v1/models response.
func (mc ModelCapabilities) List() []Capability {
	// Iterate the canonical order rather than the map, so output is
	// deterministic — a varying /v1/models body would be a cache invalidator
	// and a noisy diff for consumers.
	order := []Capability{
		CapStreaming, CapTools, CapParallelToolCalls, CapJSONMode,
		CapJSONSchema, CapVision, CapAudioInput, CapSeed,
		CapPromptCaching, CapLogprobs, CapSamplingParams, CapPenalties,
	}
	out := make([]Capability, 0, len(order))
	for _, c := range order {
		if mc.Capabilities[c] {
			out = append(out, c)
		}
	}
	return out
}

// RequiredCapabilities derives what a request needs from its own shape
// (06 §3, 05 §5.4).
//
// This is the check that makes capability mismatch explicit rather than silent.
// A request carrying an image requires vision; if no eligible target has it,
// the gateway returns capability_unsupported. It never strips the image and
// answers the text alone, because a silently-degraded multimodal answer is
// worse than an honest failure.
func RequiredCapabilities(r *Request) []Capability {
	var required []Capability
	seen := map[Capability]bool{}
	add := func(c Capability) {
		if !seen[c] {
			seen[c] = true
			required = append(required, c)
		}
	}

	if r.Stream {
		add(CapStreaming)
	}
	if len(r.Tools) > 0 {
		add(CapTools)
	}
	if r.Seed != nil {
		add(CapSeed)
	}
	if r.Temperature != nil || r.TopP != nil {
		add(CapSamplingParams)
	}
	if r.FrequencyPenalty != nil || r.PresencePenalty != nil {
		add(CapPenalties)
	}
	if r.ResponseFormat != nil {
		switch r.ResponseFormat.Type {
		case "json_object":
			add(CapJSONMode)
		case "json_schema":
			add(CapJSONSchema)
		}
	}
	for _, m := range r.Messages {
		for _, p := range m.Parts() {
			switch p.Type {
			case PartImage:
				add(CapVision)
			case PartAudio:
				add(CapAudioInput)
			}
		}
	}
	return required
}

// Parts returns the message's typed content parts, or nil for text-only content.
func (m Message) Parts() []ContentPart { return m.Content.Parts }

// Missing returns the capabilities a request requires that the model does not
// declare. An empty result means the model can serve the request.
func Missing(mc ModelCapabilities, r *Request) []Capability {
	var missing []Capability
	for _, c := range RequiredCapabilities(r) {
		if !mc.Has(c) {
			missing = append(missing, c)
		}
	}
	return missing
}
