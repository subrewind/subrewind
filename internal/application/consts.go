// SPDX-License-Identifier: AGPL-3.0-only

package application

import "github.com/subrewind/subrewind/internal/domain/settings"

// settingsKeyLemma is the settings key holding the identity of the lemma
// processor the lemma index was built with. Search compares it against the live
// processor: when they differ (the language service was restarted with another
// model, or it is down and the fallback is in use) lemma matching would silently
// miss hits, so the query degrades to exact matching and says so.
const settingsKeyLemma = settings.KeyLemmaProcessor
