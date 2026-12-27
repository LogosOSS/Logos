/** Likert 1–5 axes for spider charts (extensible; v1 = latency/quality/price). */
export type ModelProfileRatings = Record<string, number>;

export interface Model {
  id: number;
  name: string;
  description: string | null;
  tags: string | null;
  /** Comma-joined alternative names the model can be requested by. */
  aliases: string | null;
  weight_latency: number | null;
  weight_accuracy: number | null;
  weight_cost: number | null;
  weight_quality: number | null;
  /** Likert 1–5 profile for spider charts (latency / quality / price, …). */
  profile_ratings?: ModelProfileRatings | null;
  /** Only present for logos_admin (the endpoint is open to all roles). */
  last_used_at?: string | null;
  /** The one model coding tools such as claude-logos start on when the user picks none. */
  recommended_default?: boolean;
}

/** One model alias with its current model and the grants that follow it. */
export interface ModelAliasEntry {
  id: number;
  alias: string;
  model_id: number;
  model_name: string;
  team_grants: number;
  key_grants: number;
}

export interface AddModelPayload {
  name: string;
  description?: string;
  tags?: string;
  aliases?: string[];
  worse_latency_id?: number;
  worse_accuracy_id?: number;
  worse_cost_id?: number;
  worse_quality_id?: number;
}

export interface UpdateModelPayload {
  model_id: number;
  name?: string;
  description?: string;
  tags?: string;
  /** Full replacement list; an empty list removes all aliases. */
  aliases?: string[];
  /** Aliases of other models that move to this model in the same transaction as the edit. */
  move_aliases?: string[];
  weight_latency?: number;
  weight_accuracy?: number;
  weight_cost?: number;
  weight_quality?: number;
  /** Full replacement map of Likert 1–5 ratings (empty object clears). */
  profile_ratings?: ModelProfileRatings;
  /** True moves the recommended default to this model; false clears it here. */
  recommended_default?: boolean;
}
