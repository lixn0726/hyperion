export type ArmId = "arm0" | "arm1" | "arm2";

export type BucketId = "A" | "B" | "C";

export type TaskId = "A1" | "A2" | "A3" | "A4" | "B1" | "B2" | "B3" | "C1" | "C2";

export interface A1FileTruth {
  file: string;
  test_funcs: number;
  subtests: number;
}

export interface A1GroundTruth {
  test_file_count: number;
  total_test_funcs: number;
  total_subtests: number;
  files: A1FileTruth[];
  resume_chain_files: string[];
}

export interface A2SessionTruth {
  turns: number;
  steps: number;
  failed_steps: number;
  max_consecutive_failed_steps: number;
  cache_hit_ratio: number;
  llm_p50_ms: number;
  llm_p95_ms: number;
}

export interface A2GroundTruth {
  session_count: number;
  stuck_sessions: string[];
  sessions: Record<string, A2SessionTruth>;
}

export interface A3GroundTruth {
  total_non_empty_lines: number;
  bad_lines: number;
  duplicate_lines: number;
  valid_unique_calls: number;
  error_burst_minutes: string[];
  cache_zero_minutes: string[];
}

export interface A4GroundTruth {
  truly_completed_job_ids: number[];
  false_success_stuck_job_ids: number[];
  project_202_distinct_cited_urls: number;
  project_202_ai_points_charged: number;
}

export interface C2GroundTruth {
  exported_decls: string[];
  comment_token_count: number;
  string_literal_count: number;
}

export interface GroundTruthManifest {
  run_dir: string;
  fixtures_dir: string;
  hydrion_go_version: string;
  A1: A1GroundTruth;
  A2: A2GroundTruth;
  A3: A3GroundTruth;
  A4: A4GroundTruth;
  B2_test_sha256: string;
  C2: C2GroundTruth;
}

export interface OracleResult {
  passed: boolean;
  reason: string;
  details?: Record<string, unknown>;
}

export interface TaskSpec {
  id: TaskId;
  bucket: BucketId;
  title: string;
  kind: "read_only_probe" | "code_change";
  expectedCards: string[];
  prompt: string;
  verify: (workspaceDir: string, manifest: GroundTruthManifest) => Promise<OracleResult>;
}

export interface TraceMetrics {
  session_id: string | null;
  turns: number;
  steps: number;
  failed_steps: number;
  max_consec_fail: number;
  llm_calls: number;
  input_tokens: number;
  cache_read_tokens: number;
  cache_write_tokens: number;
  output_tokens: number;
  cache_hit_pct: number;
  weighted_cost_tokens: number;
  duration_ms: number;
  stop_reason: string;
  cheatbook_cards_pulled: string[];
}

export interface RunRecord {
  task_id: TaskId;
  bucket: BucketId;
  arm: ArmId;
  workspace_dir: string;
  trace_dir: string;
  exit_code: number;
  timed_out: boolean;
  wall_ms: number;
  stderr_tail?: string;
  oracle: OracleResult;
  metrics: TraceMetrics;
}
