### Added

- Optional `tierChildren.vision` for `tier-auto`: image, PDF or video input on
  the current user turn routes deterministically to the configured vision child
  before the text classifier. The classifier keeps its four difficulty labels
  and can never answer `vision`; audio-only input, text that mentions an image,
  image-generation prompts and media from older turns keep the text path. With
  no `vision` mapping, the previous classifier route is unchanged.
- The vision child is filtered to seats whose resolved provider/model
  capabilities serve every required hard capability. An unusable pool is an
  explicit HTTP 400 (`invalid_request`) with no capacity-adapter or other-tier
  fallback; model access denials keep their 403. Live catalog vision metadata is
  presence-aware: an explicit false may deny a static true, an absent value
  does not, and feeds publish no pdf/video so those stay static.
- Vision reasoning defaults to medium when `tierReasoning` is enabled. An
  operator `vision` entry or the client's explicit reasoning intent wins, and
  tool continuations keep the pinned tier, model and effort.
