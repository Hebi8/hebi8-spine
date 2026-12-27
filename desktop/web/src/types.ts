export * from "./typesExt";

export type ProviderName = "gemini" | "chatgpt" | "claude";

export interface Account {
  provider: string;
  account_key: string;
  label?: string;
  scope?: string;
  domain?: string;
  inject_mode?: "" | "auto" | "manual" | "off";
  compile_policy?: "" | "compile" | "archive_only";
  discovered?: boolean;
  label_explicit?: boolean;
}

export interface SyncCursor {
  provider: string;
  account_key: string;
  stream: string;
  watermark_ms: number;
  cooldown_until_ms: number;
  status: string;
  last_error?: string;
  updated_at_ms: number;
}

export interface RunningSession {
  provider: string;
  account_key: string;
  conv_id: string;
}

export interface SyncState {
  cursors: SyncCursor[];
  running_keys: string[];
  running_sessions: RunningSession[];
  ws_clients: number;
  pending_subsessions: number;
  unprojected_compile: number;
}

export interface Session {
  session_key: string;
  rev: number;
  provider: ProviderName;
  conv_id: string;
  account_key: string;
  parent_key?: string;
  is_spawned: boolean;
  kind: "chat" | "task" | "scheduled" | "subagent";
  status?: string;
  title: string;
  model?: string;
  scope_hint: string;
  domain_hint?: string;
  compile_policy: "compile" | "archive_only";
  triage_state?: string;
  h8c_key?: string;
  h8c_rev?: number;
  h8c_last_error?: string;
  message_count: number;
  tool_call_count: number;
  created_at_ms: number;
  updated_at_ms: number;
  projected_rev: number;
  raw_hash: string;
}

export interface ToolCall {
  call: string;
  tool: string;
  input?: string;
  output?: string;
  error?: boolean;
  agent?: string;
}

export interface Artifact {
  kind: string;
  title?: string;
  content: string;
}

export interface Message {
  id?: number;
  turn_key: string;
  seq: number;
  role: "user" | "assistant" | "system" | "tool";
  is_approval_echo?: boolean;
  text: string;
  thinking?: string;
  calls?: ToolCall[];
  artifacts?: Artifact[];
  model?: string;
  created_at_ms?: number;
  sidechain?: string;
}

export interface SessionTreeNode {
  session: Session;
  messages: Message[];
  children?: SessionTreeNode[];
}

export interface CoreFile {
  name: string;
  content: string;
  sha256?: string;
  updated_at: number;
}

export interface SlotRule {
  slot_key: string;
  domain: string;
  category: string;
  scope_filter: string;
  statement: string;
  premise?: string;
  authority_anchor?: string;
  decided_at: number;
  active: boolean;
  anchors?: string[];
}

export interface EventNote {
  id: string;
  domain: string;
  kind: string;
  status_tag?: string;
  title: string;
  decision?: string;
  tech_why?: string;
  pain_summary?: string;
  premise?: string;
  occurred_at: number;
  retracted?: boolean;
  retracted_reason?: string;
}

export interface OpenWork {
  work_key: string;
  domain: string;
  actor?: string;
  status: string;
  summary: string;
  next_step?: string;
  updated_at: number;
  anchor?: string;
  anchors?: string[];
}

export interface Mark {
  trigger_key: string;
  match_tokens?: string;
  valence: number;
  hit_count: number;
  half_life_days: number;
  lesson: string;
  is_self_friction?: boolean;
  last_hit_at: number;
  anchors?: string[];
  effective_weight: number;
}

export interface ThreadItem {
  id: string;
  domain: string;
  status: string;
  curiosity: string;
  expectation?: string;
  falsify_if?: string;
  heat: number;
  opened_at: number;
  updated_at: number;
  resolved_at?: number;
  resolution_note?: string;
}

export interface TrunkNode {
  id: string;
  level: number;
  kind: string;
  domain: string;
  day_local: string;
  occurred_at: number;
  covers_from: string;
  covers_to: string;
  summary_text: string;
  pinned?: boolean;
  redacted?: boolean;
  author_model?: string;
  created_at: number;
  anchors?: string[];
}

export interface Proposal {
  id: string;
  domain: string;
  kind: string;
  reason?: string;
  target_key?: string;
  summary: string;
  payload_json?: string;
  anchors?: string[];
  status: string;
  created_at: number;
  resolved_at?: number;
  resolution_note?: string;
  pending_verify?: boolean;
}

export interface SpineView {
  profile: string;
  domains: string[];
  default_domain: string;
  scope_visibility?: Record<string, string[]>;
  quotas: Record<string, number>;
  has_snapshot: boolean;
  snapshot_rev: number;
  pending_outbox: number;
  pending_records: Record<string, number>;
  pending_proposals: Record<string, string>;
  pending_core: Record<string, boolean>;
  core: Record<string, CoreFile>;
  slot_rules: SlotRule[];
  event_notes: EventNote[];
  open_works: OpenWork[];
  marks: Mark[];
  threads: ThreadItem[];
  trunk_nodes: TrunkNode[];
  proposals: Proposal[];
}
