package engine

import "github.com/gogol-ai/gogol/internal/engine/push"

// Forges are the hosting services a push can open a pull request on. The
// engine's maker gives New a set, a forge.Registry; only package push uses
// it, and declares it.
type Forges = push.Forges
