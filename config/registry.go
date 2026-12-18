package config

// ProviderRegistry contains the built-in provider definitions (URLs,
// auth styles, and model references). User configs are merged on top of
// these defaults at startup.
var ProviderRegistry = map[string]ProviderEntry{
	"gemini": {
		URL:       "https://generativelanguage.googleapis.com/v1beta/openai/chat/completions",
		AuthStyle: "bearer+x-goog",
	},
	"deepseek": {
		URL:       "https://api.deepseek.com/chat/completions",
		AuthStyle: "bearer",
		// DeepSeek peak hours (verified against the official rate card,
		// 2026-09): 01:00–04:00 and 06:00–10:00 UTC Monday–Friday; every
		// other hour, including weekends, bills at the off-peak rate.
		PeakWindows: []PeakWindow{
			{Start: "01:00", End: "04:00", WeekdaysOnly: true},
			{Start: "06:00", End: "10:00", WeekdaysOnly: true},
		},
	},
	"zai": {
		URL:       "https://api.z.ai/api/paas/v4/chat/completions",
		AuthStyle: "bearer",
	},
	"zai-coding-plan": {
		URL:       "https://api.z.ai/api/coding/paas/v4/chat/completions",
		AuthStyle: "bearer",
		// The GLM Coding Plan enforces per-model concurrency and a quota,
		// not RPM/TPM. Built-in 0 disables both governance dimensions for
		// this provider so mid-size bursts never spurious-skip; users can
		// still set explicit limits in their config.
		RatelimitMaxRPM: PtrTo(0),
		RatelimitMaxTPM: PtrTo(0),
		// Peak quota hours: Mon–Fri 14:00–18:00 Singapore (UTC+8) =
		// 06:00–10:00 UTC, on both the legacy per-prompt and the credits
		// plans (verified against the z.ai peak-hours documentation,
		// 2026-12). The window feeds time-of-day cost labels and the
		// optional peak_routing policy; operators override it via
		// peak_windows.
		PeakWindows: []PeakWindow{{Start: "06:00", End: "10:00", WeekdaysOnly: true}},
	},
	"groq": {
		URL:       "https://api.groq.com/openai/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"together": {
		URL:       "https://api.together.xyz/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"anthropic": {
		URL:       "https://api.anthropic.com/v1/messages",
		AuthStyle: "anthropic",
		// The Messages API accepts an Idempotency-Key and replays the
		// original response for a repeated key (NENYA-165): a
		// gateway-initiated retry can be exactly-once instead of billed
		// twice.
		IdempotencyHeader: PtrTo("Idempotency-Key"),
	},
	"mistral": {
		URL:       "https://api.mistral.ai/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"xai": {
		URL:       "https://api.x.ai/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"perplexity": {
		URL:       "https://api.perplexity.ai/chat/completions",
		AuthStyle: "bearer",
	},
	"cohere": {
		URL:       "https://api.cohere.com/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"deepinfra": {
		URL:       "https://api.deepinfra.com/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"openrouter": {
		URL:       "https://openrouter.ai/api/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"nvidia_free": {
		URL:       "https://integrate.api.nvidia.com/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"openai": {
		URL: "https://api.openai.com/v1/chat/completions",
		FormatURLs: map[string]string{
			// NENYA-337: models that reject function tools + reasoning_effort
			// on chat completions route here via format "openai-responses"
			// (routing.FormatOpenAIResponses; config cannot import routing).
			"openai-responses": "https://api.openai.com/v1/responses",
		},
		AuthStyle: "bearer",
	},
	"qwen_free": {
		URL:       "https://dashscope.aliyuncs.com/compatible-mode/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"minimax_free": {
		URL:       "https://api.minimax.chat/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"sambanova": {
		URL:       "https://api.sambanova.ai/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"cerebras": {
		URL:       "https://api.cerebras.ai/v1/chat/completions",
		AuthStyle: "bearer",
	},
	"github": {
		URL:       "https://models.inference.ai.azure.com/chat/completions",
		AuthStyle: "bearer",
	},
	"nvidia": {
		URL:       "https://integrate.api.nvidia.com/v1/chat/completions",
		AuthStyle: "bearer",
		Models: []ModelRef{
			{ID: "chat/llama3-8b-instruct", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/llama3-70b-instruct", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/mistral-7b-instruct", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/mixtral-8x7b-instruct", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/gemma-2b-it", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/gemma-7b-it", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/code-llama-7b-instruct", MaxContext: 16384, MaxOutput: 16384},
			{ID: "chat/code-llama-13b-instruct", MaxContext: 16384, MaxOutput: 16384},
			{ID: "chat/code-llama-34b-instruct", MaxContext: 16384, MaxOutput: 16384},
			{ID: "chat/code-llama-70b-instruct", MaxContext: 16384, MaxOutput: 16384},
			{ID: "chat/yi-34b-instruct", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/yi-6b-instruct", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/phi-2", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/phi-3", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/phi-3-medium", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/phi-3-mini", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/phi-3-small", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/stablelm-2-12b", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/stablelm-2-zephyr-1.6b", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/stablelm-zephyr-3b", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/starcoder2-15b", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/starcoder2-7b", MaxContext: 8192, MaxOutput: 8192},
			{ID: "chat/starcoder2-3b", MaxContext: 8192, MaxOutput: 8192},
		},
	},
	"zen": {
		URL:       "https://opencode.ai/zen/v1/chat/completions",
		AuthStyle: "bearer",
		FormatURLs: map[string]string{
			"anthropic": "https://opencode.ai/zen/v1/messages",
			// System One decision endpoint (TypeSafe Jev). Used by
			// /v1/systemone; non_chat_models keeps these models out of chat.
			"systemone": "https://opencode.ai/zen/v1/systemone",
		},
		NonChatModels: []string{`^jev-`},
	},
	"ollama": {
		URL:       "http://127.0.0.1:11434/v1/chat/completions",
		AuthStyle: AuthStyleNone,
	},
	"moonshot": {
		URL:       "https://api.moonshot.cn/v1/chat/completions",
		AuthStyle: "bearer",
	},
}

// ModelRegistry contains the static model definitions with provider
// mapping, context limits, output limits, and pricing. Dynamic discovery
// results are merged with this registry at runtime.
var ModelRegistry = map[string]ModelEntry{
	"gemini-3.1-flash-lite-preview":  {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.25, OutputCostPer1M: 1.5}},
	"gemini-3-flash-preview":         {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.5, OutputCostPer1M: 3.0}},
	"gemini-3.5-flash":               {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 1.5, OutputCostPer1M: 9.0}},
	"gemini-2.5-flash-lite":          {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Max: 24576, ZeroAllowed: true, DynamicAllowed: true}, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.4}},
	"gemini-2.5-flash":               {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Max: 24576, ZeroAllowed: true, DynamicAllowed: true}, Pricing: PricingOverride{InputCostPer1M: 0.3, OutputCostPer1M: 2.5}},
	"gemini-2.5-pro":                 {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true}, Pricing: PricingOverride{InputCostPer1M: 1.25, OutputCostPer1M: 10.0}},
	"gemini-3.1-pro-preview":         {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 2.0, OutputCostPer1M: 12.0}},
	"gemini-3-pro-preview":           {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"low", "high"}}, Pricing: PricingOverride{InputCostPer1M: 2.0, OutputCostPer1M: 12.0}},
	"gemini-3.1-flash-image-preview": {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.5, OutputCostPer1M: 3.0}},
	"gemini-3-pro-image-preview":     {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"low", "high"}}, Pricing: PricingOverride{InputCostPer1M: 2.0, OutputCostPer1M: 12.0}},
	"gemini-3.1-flash-lite":          {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.25, OutputCostPer1M: 1.5}},
	"gemini-3.5-flash-lite":          {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.3, OutputCostPer1M: 2.5}},
	"gemini-3.6-flash":               {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.75, OutputCostPer1M: 3.75}},
	"gemini-3.7-flash":               {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.75, OutputCostPer1M: 3.75}},
	"gemini-3.8-flash":               {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.75, OutputCostPer1M: 3.75}},
	"gemini-flash-latest":            {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.3, OutputCostPer1M: 2.5}},
	"gemini-flash-lite-latest":       {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true, Levels: []string{"minimal", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.4}},
	"gemini-pro-latest":              {Provider: "gemini", MaxContext: 1048576, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 128, Max: 32768, DynamicAllowed: true}, Pricing: PricingOverride{InputCostPer1M: 1.25, OutputCostPer1M: 10.0}},

	// DeepSeek catalog notes (V4.1-Flash release, 2026-09-10):
	//   - deepseek-flash is the canonical API model ID for DeepSeek-V4.1-Flash;
	//     the legacy deepseek-v4-flash and deepseek-v4.1-flash IDs are still
	//     registered with the same rate card, while deepseek-v4-flash-vision-exp
	//     is retired upstream and not registered (it would need discovery or an
	//     explicit entry to resolve).
	//   - deepseek-v4.1-flash pricing below is the off-peak rate (peak is 2x).
	//   - Since 2026-09-14 DeepSeek serves every deepseek-v4-pro request with
	//     V4.1-Flash at Flash rates until V4.1-Pro launches, so the
	//     deepseek-v4-pro rate card overstates current spend.
	// DeepSeek rate card (official pricing page, verified 2026-09):
	// V4.1-Flash (canonical ID deepseek-flash; legacy deepseek-v4-flash /
	// deepseek-v4.1-flash are registered with the same card,
	// deepseek-v4-flash-vision-exp is not): off-peak $0.15/$0.60
	// (cache-miss input/output), peak exactly 2x ($0.30/$1.20), cache-hit
	// input $0.003 off-peak / $0.006 peak. deepseek-v4-pro: off-peak
	// $0.66/$1.98, peak $1.32/$3.96, cache-hit $0.022/$0.044. Since
	// 2026-09-14 DeepSeek serves deepseek-v4-pro requests with
	// V4.1-Flash at Flash rates until V4.1-Pro launches, so the pro rate
	// card overstates current spend.
	//
	// Note: the cached-input rate is stored at its off-peak figure and is
	// window-independent in the current cost model (a peak-hour cache hit
	// under-bills by half the cached rate — docs/COST_MODEL.md).
	"deepseek-v4-pro":     {Provider: "deepseek", MaxContext: 1000000, MaxOutput: 384000, Pricing: PricingOverride{InputCostPer1M: 0.66, OutputCostPer1M: 1.98, PeakInputCostPer1M: 1.32, PeakOutputCostPer1M: 3.96, CachedInputCostPer1M: 0.022}},
	"deepseek-v4-flash":   {Provider: "deepseek", MaxContext: 1000000, MaxOutput: 384000, Pricing: PricingOverride{InputCostPer1M: 0.15, OutputCostPer1M: 0.6, PeakInputCostPer1M: 0.3, PeakOutputCostPer1M: 1.2, CachedInputCostPer1M: 0.003}},
	"deepseek-v4.1-flash": {Provider: "deepseek", MaxContext: 1000000, MaxOutput: 384000, Pricing: PricingOverride{InputCostPer1M: 0.15, OutputCostPer1M: 0.6, PeakInputCostPer1M: 0.3, PeakOutputCostPer1M: 1.2, CachedInputCostPer1M: 0.003}},
	"deepseek-flash":      {Provider: "deepseek", MaxContext: 1000000, MaxOutput: 384000, Pricing: PricingOverride{InputCostPer1M: 0.15, OutputCostPer1M: 0.6, PeakInputCostPer1M: 0.3, PeakOutputCostPer1M: 1.2, CachedInputCostPer1M: 0.003}},

	"glm-5.1": {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 1.4, OutputCostPer1M: 4.4}},
	"glm-5.2": {Provider: "zai", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 1.4, OutputCostPer1M: 4.4}},
	// GLM-5.3 cached-input rates (NENYA-469): without them, cached input
	// bills at the miss rate — ≈5x real spend at a 97% hit ratio — silently
	// overstating /statsz totals and nenya_cost_micro_usd_total. Verified
	// against docs.z.ai pricing on 2026-12-17: glm-5.3-flash input $0.15/M,
	// cached $0.03/M, output $0.50/M; glm-5.3 input $1.40/M, cached
	// $0.26/M, output $4.40/M; cache writes free. These are API prices — on
	// a Coding Plan subscription they proxy quota share, not a bill.
	"glm-5.3":             {Provider: "zai-coding-plan", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, Levels: []string{"low", "high", "max"}}, Pricing: PricingOverride{InputCostPer1M: 1.4, OutputCostPer1M: 4.4, CachedInputCostPer1M: 0.26}},
	"glm-5.3-flash":       {Provider: "zai-coding-plan", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, Levels: []string{"low", "high", "max"}}, Pricing: PricingOverride{InputCostPer1M: 0.15, OutputCostPer1M: 0.5, CachedInputCostPer1M: 0.03}},
	"glm-5-turbo":         {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 1.2, OutputCostPer1M: 4.0}},
	"glm-5v-turbo":        {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 1.2, OutputCostPer1M: 4.0}},
	"glm-5":               {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 1.0, OutputCostPer1M: 3.2}},
	"glm-5-code":          {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 1.2, OutputCostPer1M: 5.0}},
	"glm-4.7":             {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 0.6, OutputCostPer1M: 2.2}},
	"glm-4.7-flash":       {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}},
	"glm-4.7-flashx":      {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 0.07, OutputCostPer1M: 0.4}},
	"glm-4.6":             {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 0.6, OutputCostPer1M: 2.2}},
	"glm-4.6v":            {Provider: "zai", MaxContext: 128000, MaxOutput: 32768, Thinking: ModelThinkingConfig{Min: 1024, Max: 32768}, Pricing: PricingOverride{InputCostPer1M: 0.3, OutputCostPer1M: 0.9}},
	"glm-4.5":             {Provider: "zai", MaxContext: 128000, MaxOutput: 96000, Thinking: ModelThinkingConfig{Min: 1024, Max: 96000}, Pricing: PricingOverride{InputCostPer1M: 0.6, OutputCostPer1M: 2.2}},
	"glm-4.5-air":         {Provider: "zai", MaxContext: 128000, MaxOutput: 96000, Thinking: ModelThinkingConfig{Min: 1024, Max: 96000}, Pricing: PricingOverride{InputCostPer1M: 0.2, OutputCostPer1M: 1.1}},
	"glm-4.5-flash":       {Provider: "zai", MaxContext: 128000, MaxOutput: 96000, Thinking: ModelThinkingConfig{Min: 1024, Max: 96000}},
	"glm-4.5v":            {Provider: "zai", MaxContext: 64000, MaxOutput: 16384, Thinking: ModelThinkingConfig{Min: 1024, Max: 16384}, Pricing: PricingOverride{InputCostPer1M: 0.6, OutputCostPer1M: 1.8}},
	"glm-4.5-airx":        {Provider: "zai", MaxContext: 128000, MaxOutput: 96000, Thinking: ModelThinkingConfig{Min: 1024, Max: 96000}, Pricing: PricingOverride{InputCostPer1M: 1.1, OutputCostPer1M: 4.5}},
	"glm-4.5-x":           {Provider: "zai", MaxContext: 128000, MaxOutput: 96000, Thinking: ModelThinkingConfig{Min: 1024, Max: 96000}, Pricing: PricingOverride{InputCostPer1M: 2.2, OutputCostPer1M: 8.9}},
	"glm-4.6v-flash":      {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}},
	"glm-4.6v-flashx":     {Provider: "zai", MaxContext: 200000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 0.04, OutputCostPer1M: 0.4}},
	"glm-4-32b-0414-128k": {Provider: "zai", MaxContext: 128000, MaxOutput: 16000, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.1}},

	"nemotron-3-super": {Provider: "nvidia_free", MaxContext: 4000, MaxOutput: 1024, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.1}},

	"qwen-3.6-plus": {Provider: "qwen_free", MaxContext: 8000, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.1}},

	"minimax-m2.5": {Provider: "minimax_free", MaxContext: 8000, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.1}},

	"llama-3.3-70b-versatile":                       {Provider: "groq", MaxContext: 131072, MaxOutput: 32768, Pricing: PricingOverride{InputCostPer1M: 0.59, OutputCostPer1M: 0.79}},
	"llama-3.1-8b-instant":                          {Provider: "groq", MaxContext: 131072, MaxOutput: 131072, Pricing: PricingOverride{InputCostPer1M: 0.05, OutputCostPer1M: 0.08}},
	"meta-llama/llama-4-maverick-17b-128e-instruct": {Provider: "groq", MaxContext: 131072, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 0.2, OutputCostPer1M: 0.6}},
	"meta-llama/llama-4-scout-17b-16e-instruct":     {Provider: "groq", MaxContext: 131072, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 0.11, OutputCostPer1M: 0.34}},
	"moonshotai/kimi-k2-instruct-0905":              {Provider: "groq", MaxContext: 262144, MaxOutput: 16384, Pricing: PricingOverride{InputCostPer1M: 1.0, OutputCostPer1M: 3.0}},
	"openai/gpt-oss-120b":                           {Provider: "groq", MaxContext: 131072, MaxOutput: 65536, Pricing: PricingOverride{InputCostPer1M: 0.15, OutputCostPer1M: 0.6}},
	"openai/gpt-oss-20b":                            {Provider: "groq", MaxContext: 131072, MaxOutput: 65536, Pricing: PricingOverride{InputCostPer1M: 0.075, OutputCostPer1M: 0.3}},
	"qwen/qwen3-32b":                                {Provider: "groq", MaxContext: 131000, MaxOutput: 131000, Pricing: PricingOverride{InputCostPer1M: 0.29, OutputCostPer1M: 0.59}},
	"qwen/qwen3.6-27b":                              {Provider: "groq", MaxContext: 131072, MaxOutput: 16384, Pricing: PricingOverride{InputCostPer1M: 0.6, OutputCostPer1M: 3.0}},
	"qwen/qwen3.8-27b":                              {Provider: "groq", MaxContext: 131042, MaxOutput: 16384, Pricing: PricingOverride{InputCostPer1M: 0.8, OutputCostPer1M: 4.0}},

	"llama-3.1-405b-instruct": {Provider: "sambanova", MaxContext: 128000, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.1}},

	"llama-3.3-70b": {Provider: "cerebras", MaxContext: 8192, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.1}},

	"gpt-4o":                {Provider: "github", MaxContext: 8000, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 2.5, OutputCostPer1M: 10.0}},
	"phi-3.5-mini-instruct": {Provider: "github", MaxContext: 128000, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 0.1, OutputCostPer1M: 0.1}},

	"qwen2.5-72b-turbo": {Provider: "together", MaxContext: 32768, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 0.9, OutputCostPer1M: 0.9}},

	"claude-opus-4-5":            {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 64000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true}, Pricing: PricingOverride{InputCostPer1M: 5.0, CacheWriteCostPer1M: 6.25, CacheWrite1hCostPer1M: 10, OutputCostPer1M: 25.0}},
	"claude-opus-4-1-20250805":   {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 32000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 15.0, CacheWriteCostPer1M: 18.75, CacheWrite1hCostPer1M: 30, OutputCostPer1M: 75.0}},
	"claude-opus-4-0":            {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 32000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 15.0, CacheWriteCostPer1M: 18.75, CacheWrite1hCostPer1M: 30, OutputCostPer1M: 75.0}},
	"claude-sonnet-4-5":          {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 64000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true}, Pricing: PricingOverride{InputCostPer1M: 3.0, CacheWriteCostPer1M: 3.75, CacheWrite1hCostPer1M: 6, OutputCostPer1M: 15.0}},
	"claude-sonnet-4-0":          {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 64000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 3.0, CacheWriteCostPer1M: 3.75, CacheWrite1hCostPer1M: 6, OutputCostPer1M: 15.0}},
	"claude-haiku-4-5":           {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 64000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true}, Pricing: PricingOverride{InputCostPer1M: 1.0, CacheWriteCostPer1M: 1.25, CacheWrite1hCostPer1M: 2, OutputCostPer1M: 5.0}},
	"claude-opus-4-7":            {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 5.0, CacheWriteCostPer1M: 6.25, CacheWrite1hCostPer1M: 10, OutputCostPer1M: 25.0}},
	"claude-opus-4-8":            {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 5.0, CacheWriteCostPer1M: 6.25, CacheWrite1hCostPer1M: 10, OutputCostPer1M: 25.0}},
	"claude-opus-5":              {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 5.0, CacheWriteCostPer1M: 6.25, CacheWrite1hCostPer1M: 10, OutputCostPer1M: 25.0}},
	"claude-fable-5":             {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 10.0, CacheWriteCostPer1M: 12.5, CacheWrite1hCostPer1M: 20, OutputCostPer1M: 50.0}},
	"claude-fable-5-1":           {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 10.0, CacheWriteCostPer1M: 12.5, CacheWrite1hCostPer1M: 20, OutputCostPer1M: 50.0}},
	"claude-sonnet-5":            {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 2.0, CacheWriteCostPer1M: 2.5, CacheWrite1hCostPer1M: 4, OutputCostPer1M: 10.0}},
	"claude-mythos-5":            {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 10.0, CacheWriteCostPer1M: 12.5, CacheWrite1hCostPer1M: 20, OutputCostPer1M: 50.0}},
	"claude-mythos-5-1":          {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Adaptive: true, Levels: []string{"low", "medium", "high", "xhigh", "max"}}, Pricing: PricingOverride{InputCostPer1M: 10.0, CacheWriteCostPer1M: 12.5, CacheWrite1hCostPer1M: 20, OutputCostPer1M: 50.0}},
	"claude-opus-4-6":            {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Levels: []string{"low", "medium", "high", "max"}}, Pricing: PricingOverride{InputCostPer1M: 5.0, CacheWriteCostPer1M: 6.25, CacheWrite1hCostPer1M: 10, OutputCostPer1M: 25.0}},
	"claude-sonnet-4-6":          {Provider: "anthropic", Format: "anthropic", MaxContext: 1000000, MaxOutput: 64000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000, ZeroAllowed: true, Levels: []string{"low", "medium", "high", "max"}}, Pricing: PricingOverride{InputCostPer1M: 3.0, CacheWriteCostPer1M: 3.75, CacheWrite1hCostPer1M: 6, OutputCostPer1M: 15.0}},
	"claude-3-7-sonnet-20250219": {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 64000, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 3.0, CacheWriteCostPer1M: 3.75, CacheWrite1hCostPer1M: 6, OutputCostPer1M: 15.0}},
	"claude-3-5-sonnet-20241022": {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 8192, Thinking: ModelThinkingConfig{Min: 1024, Max: 128000}, Pricing: PricingOverride{InputCostPer1M: 3.0, CacheWriteCostPer1M: 3.75, CacheWrite1hCostPer1M: 6, OutputCostPer1M: 15.0}},
	"claude-3-5-haiku-latest":    {Provider: "anthropic", Format: "anthropic", MaxContext: 200000, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 0.25, CacheWriteCostPer1M: 0.3125, CacheWrite1hCostPer1M: 0.5, OutputCostPer1M: 1.25}},

	"mistral-large-latest":    {Provider: "mistral", MaxContext: 256000, MaxOutput: 262144, Pricing: PricingOverride{InputCostPer1M: 4.0, OutputCostPer1M: 12.0}},
	"mistral-small-latest":    {Provider: "mistral", MaxContext: 256000, MaxOutput: 256000, Pricing: PricingOverride{InputCostPer1M: 0.2, OutputCostPer1M: 0.6}},
	"mistral-medium-latest":   {Provider: "mistral", MaxContext: 256000, MaxOutput: 16384, Pricing: PricingOverride{InputCostPer1M: 2.7, OutputCostPer1M: 8.1}},
	"codestral-latest":        {Provider: "mistral", MaxContext: 128000, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 0.3, OutputCostPer1M: 0.3}},
	"devstral-medium-latest":  {Provider: "mistral", MaxContext: 256000, MaxOutput: 262144, Pricing: PricingOverride{InputCostPer1M: 0.2, OutputCostPer1M: 0.6}},
	"magistral-medium-latest": {Provider: "mistral", MaxContext: 128000, MaxOutput: 16384, Pricing: PricingOverride{InputCostPer1M: 2.5, OutputCostPer1M: 7.5}},
	"pixtral-large-latest":    {Provider: "mistral", MaxContext: 128000, MaxOutput: 128000, Pricing: PricingOverride{InputCostPer1M: 0.2, OutputCostPer1M: 0.6}},

	"grok-4":                       {Provider: "xai", MaxContext: 256000, MaxOutput: 64000, Pricing: PricingOverride{InputCostPer1M: 5.0, OutputCostPer1M: 15.0}},
	"grok-4-fast":                  {Provider: "xai", MaxContext: 2000000, MaxOutput: 32000, Pricing: PricingOverride{InputCostPer1M: 0.5, OutputCostPer1M: 5.0}},
	"grok-3":                       {Provider: "xai", MaxContext: 131072, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 3.0, OutputCostPer1M: 12.0}},
	"grok-3-fast":                  {Provider: "xai", MaxContext: 131072, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 0.5, OutputCostPer1M: 5.0}},
	"grok-3-mini":                  {Provider: "xai", MaxContext: 131072, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 0.5, OutputCostPer1M: 5.0}},
	"grok-4.3":                     {Provider: "xai", MaxContext: 1000000, MaxOutput: 65536, Thinking: ModelThinkingConfig{ZeroAllowed: true, Levels: []string{"none", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 1.25, OutputCostPer1M: 2.5}},
	"grok-build-0.1":               {Provider: "xai", MaxContext: 256000, MaxOutput: 256000, Pricing: PricingOverride{InputCostPer1M: 1.0, OutputCostPer1M: 2.0}},
	"grok-4.20-0309-reasoning":     {Provider: "xai", MaxContext: 2000000, MaxOutput: 65536, Pricing: PricingOverride{InputCostPer1M: 1.25, OutputCostPer1M: 2.5}},
	"grok-4.20-0309-non-reasoning": {Provider: "xai", MaxContext: 2000000, MaxOutput: 65536, Pricing: PricingOverride{InputCostPer1M: 1.25, OutputCostPer1M: 2.5}},
	"grok-4.20-multi-agent-0309":   {Provider: "xai", MaxContext: 2000000, MaxOutput: 65536, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 1.25, OutputCostPer1M: 2.5}},
	"grok-4.1-fast":                {Provider: "xai", MaxContext: 2000000, MaxOutput: 30000, Thinking: ModelThinkingConfig{ZeroAllowed: true, Levels: []string{"none", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 1.25, OutputCostPer1M: 2.5}},
	"grok-4.5":                     {Provider: "xai", MaxContext: 500000, MaxOutput: 65536, Thinking: ModelThinkingConfig{ZeroAllowed: true, Levels: []string{"none", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 2.0, OutputCostPer1M: 6.0}},
	"grok-4.6":                     {Provider: "xai", MaxContext: 500000, MaxOutput: 65536, Thinking: ModelThinkingConfig{ZeroAllowed: true, Levels: []string{"none", "low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 2.0, OutputCostPer1M: 6.0}},
	"grok-composer-2.5-fast":       {Provider: "xai", MaxContext: 200000, MaxOutput: 32768},

	"sonar-pro":           {Provider: "perplexity", MaxContext: 200000, MaxOutput: 8192, Pricing: PricingOverride{InputCostPer1M: 3.0, OutputCostPer1M: 15.0}},
	"sonar-reasoning-pro": {Provider: "perplexity", MaxContext: 128000, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 2.0, OutputCostPer1M: 8.0}},
	"sonar-deep-research": {Provider: "perplexity", MaxContext: 128000, MaxOutput: 32768, Pricing: PricingOverride{InputCostPer1M: 2.0, OutputCostPer1M: 8.0}},
	"sonar":               {Provider: "perplexity", MaxContext: 128000, MaxOutput: 4096, Pricing: PricingOverride{InputCostPer1M: 1.0, OutputCostPer1M: 1.0}},

	"qwen3.5-plus":             {Provider: "zen", MaxContext: 131072, MaxOutput: 8192},
	"minimax-m2.7":             {Provider: "zen", MaxContext: 200000, MaxOutput: 8192},
	"minimax-m2.5-free":        {Provider: "zen", MaxContext: 200000, MaxOutput: 8192},
	"kimi-k2.6":                {Provider: "zen", MaxContext: 262144, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true}},
	"kimi-k2.5":                {Provider: "zen", MaxContext: 131072, MaxOutput: 32768, Thinking: ModelThinkingConfig{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true}},
	"kimi-k2-thinking":         {Provider: "zen", MaxContext: 131072, MaxOutput: 32768, Thinking: ModelThinkingConfig{Min: 1024, Max: 32000, ZeroAllowed: true, DynamicAllowed: true}},
	"kimi-k2":                  {Provider: "moonshot", MaxContext: 131072, MaxOutput: 32768},
	"kimi-k2.7-code":           {Provider: "moonshot", MaxContext: 262144, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 1024, Max: 32000, DynamicAllowed: true, Levels: []string{"low", "medium", "high"}}},
	"kimi-k2.7-code-highspeed": {Provider: "moonshot", MaxContext: 262144, MaxOutput: 65536, Thinking: ModelThinkingConfig{Min: 1024, Max: 32000, ZeroAllowed: false, DynamicAllowed: true, Levels: []string{"low", "medium", "high"}}, Pricing: PricingOverride{InputCostPer1M: 1.9, OutputCostPer1M: 8.0}},
	"big-pickle":               {Provider: "zen", MaxContext: 200000, MaxOutput: 8192},
	"ling-2.6-flash-free":      {Provider: "zen", MaxContext: 200000, MaxOutput: 8192},
	"hy3-preview-free":         {Provider: "zen", MaxContext: 131072, MaxOutput: 8192},
	"nemotron-3-super-free":    {Provider: "zen", MaxContext: 4000, MaxOutput: 1024},
	"gpt-5-nano":               {Provider: "zen", MaxContext: 200000, MaxOutput: 8192},
	"gpt-5.2":                  {Provider: "openai", MaxContext: 400000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"none", "low", "medium", "high", "xhigh"}}},
	"gpt-5.3-codex":            {Provider: "openai", MaxContext: 400000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}},
	"gpt-5.3-codex-spark":      {Provider: "openai", MaxContext: 128000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}},
	"gpt-5.4":                  {Provider: "openai", MaxContext: 1050000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}},
	"gpt-5.4-mini":             {Provider: "openai", MaxContext: 400000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}},
	"gpt-5.5":                  {Provider: "openai", MaxContext: 272000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}},
	"gpt-5.4-nano":             {Provider: "openai", MaxContext: 400000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}, Pricing: PricingOverride{InputCostPer1M: 0.18, OutputCostPer1M: 1.1}},
	"gpt-5.5-pro":              {Provider: "openai", MaxContext: 1050000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}, Pricing: PricingOverride{InputCostPer1M: 27.27, OutputCostPer1M: 163.64}},
	"codex-auto-review":        {Provider: "openai", MaxContext: 272000, MaxOutput: 128000, Thinking: ModelThinkingConfig{Levels: []string{"low", "medium", "high", "xhigh"}}},
}
