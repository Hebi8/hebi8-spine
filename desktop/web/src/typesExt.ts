export interface H8CNodeSummary {
  id: string;
  name: string;
  self?: boolean;
  online: boolean;
  archive?: boolean;
  synced_at?: string;
  sessions: number;
  protocol?: number;
  version?: string;
  incompatible?: boolean;
  note?: string;
}

export interface H8CStatus {
  id?: string;
  name?: string;
  node_id?: string;
  node_name?: string;
  version?: string;
  online?: boolean;
  archive?: boolean;
  sessions?: number;
  node?: { id?: string; name?: string };
  peers?: H8CNodeSummary[];
  nodes?: H8CNodeSummary[];
}

export interface H8CSession {
  ref?: string;
  node_id?: string;
  node?: string;
  online?: boolean;
  incompatible?: boolean;
  gone?: boolean;
  key: string;
  agent?: string;
  app?: string;
  title?: string;
  project?: string;
  project_path?: string;
  branch?: string;
  model?: string;
  created_at?: string;
  updated_at?: string;
  messages?: number;
  parent?: string;
  spawned?: boolean;
  archived?: boolean;
  reader?: string;
  tool_calls?: number;
}

export interface H8CSessionsResponse {
  nodes?: H8CNodeSummary[];
  sessions?: H8CSession[];
  next?: string;
}

export interface H8CMessageCall {
  call?: string;
  tool?: string;
  input?: string;
  output?: string;
  error?: boolean;
  files?: Array<{ path: string; op?: string }>;
}

export interface H8CMessage {
  id?: number;
  seq?: number;
  turn_key?: string;
  role?: string;
  text?: string;
  thinking?: string;
  model?: string;
  kind?: string;
  time?: number;
  sidechain?: string;
  calls?: H8CMessageCall[];
  artifacts?: Array<{ kind?: string; title?: string; content?: string }>;
}

export interface H8CMessagesResponse {
  node?: string;
  key?: string;
  rev?: number;
  messages?: H8CMessage[];
  items?: H8CMessage[];
  next?: number;
  more?: boolean;
}

export interface H8CSearchHit {
  node?: string;
  key?: string;
  agent?: string;
  title?: string;
  project?: string;
  id?: number;
  seq?: number;
  role?: string;
  snippet?: string;
  text?: string;
  time?: number;
}

export interface H8CSessionSearchHit {
  key: string;
  ref: string;
  node: string;
  node_id: string;
  title: string;
  project: string;
  rev: number;
  hits: number;
  first: number;
  last: number;
  updated_at: number;
}

export interface H8CSearchResponse {
  sessions?: H8CSessionSearchHit[];
  hits?: H8CSearchHit[];
  results?: H8CSearchHit[];
  items?: H8CSearchHit[];
}

export interface PrismBudgets {
  companion_total: number;
  craft_total: number;
  worker_total: number;
  redline_max: number;
  section1_max: number;
  section2_max: number;
  section3_max: number;
}

export interface PrismSection {
  id: string;
  label: string;
  tags: string[];
  estimated_tokens: number;
  budget: number;
  chars: number;
  content: string;
}

export type PrismItemStatus =
  | "included"
  | "pinned_never_clipped"
  | "domain_isolated"
  | "scope_filtered"
  | "budget_folded"
  | "inactive"
  | string;

export interface PrismItem {
  id: string;
  kind: string;
  title: string;
  domain?: string;
  status: PrismItemStatus;
}

export interface PrismReport {
  scope: string;
  profile: string;
  mode: string;
  visible_domains: string[];
  budgets: PrismBudgets;
  sections: PrismSection[];
  items: PrismItem[];
  xml: string;
  total_chars: number;
}

export interface SpineHooksRequest {
  action?: "setup" | "enable" | "disable" | string;
  target?: "claude" | "codex" | "antigravity" | "all" | string;
  dry_run?: boolean;
}

export type SpineHooksInfo = Record<string, unknown>;
export type SpineSettings = Record<string, unknown>;

export interface RecallResult {
  query?: string;
  visible_domains: string[];
  expanded_terms?: string[][];
  rules: import("./types").SlotRule[];
  open_works: import("./types").OpenWork[];
  trunk?: import("./types").TrunkNode[];
  marks: import("./types").Mark[];
  notes: import("./types").EventNote[];
  proposals?: import("./types").Proposal[];
  snapshot_rev?: number;
}

export interface CompileResult {
  topology?: string;
  output: string;
}

export interface PairingInfo {
  endpoint: string;
  token: string;
}

export interface CodeSignSummary {
  signed: boolean;
  adhoc: boolean;
  identifier?: string;
  authority?: string;
  team_id?: string;
}

export interface StackComponentStatus {
  name: "app" | "h8s" | "h8c" | "webchat" | string;
  repo: string;
  installed: boolean;
  path?: string;
  current_version?: string;
  commit?: string;
  latest_version?: string;
  update_available: boolean;
  codesign?: CodeSignSummary;
  initialized?: boolean;
  service_installed?: boolean;
  service_running?: boolean;
  check_error?: string;
}

export interface StackStatusResponse {
  os: string;
  arch: string;
  checked_at_ms?: number;
  components: Record<string, StackComponentStatus>;
}

export interface StackInstallRequest {
  target: "h8s" | "h8c" | "webchat" | "app" | "all";
  action?: "start_service" | "init";
  force?: boolean;
  version?: string;
}

export interface StackComponentInstallResult {
  target: string;
  changed: boolean;
  installed_version?: string;
  previous_version?: string;
  path?: string;
  codesign?: CodeSignSummary;
  initialized?: boolean;
  service_started?: boolean;
  relaunch_scheduled?: boolean;
  safari_restart_needed?: boolean;
  message?: string;
}

export interface StackInstallResponse {
  ok: boolean;
  target: string;
  relaunch_scheduled?: boolean;
  safari_restart_needed?: boolean;
  app_path?: string;
  results: StackComponentInstallResult[];
}

export interface SafariExtensionStatus {
  supported: boolean;
  appex_installed: boolean;
  appex_path?: string;
  bundle_id?: string;
  host_app_path?: string;
  ephemeral_host?: boolean;
  pluginkit_registered: boolean;
  registered_path?: string;
  stale_safari_handle: boolean;
}

export interface WebChatPluginStatus {
  installed: boolean;
  bin_path?: string;
  endpoint: string;
  daemon_online: boolean;
  managed_extension_dir?: string;
  safari_extension?: SafariExtensionStatus;
  status?: Record<string, unknown>;
  error?: string;
}

export interface WebChatPluginActionRequest {
  action: "pair" | "pull" | "reveal_ext" | "open_safari_prefs";
  browser_id?: string;
  provider?: string;
}

export interface WebChatPluginActionResponse {
  ok?: boolean;
  action?: string;
  delivered?: number;
  managed_extension_dir?: string;
  pair_url?: string;
  prefs_opened?: boolean;
  safari_extension?: SafariExtensionStatus;
  output?: string;
  [key: string]: unknown;
}
