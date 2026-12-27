import { apiClient as http } from './client'

export interface Page<T> {
  items: T[]
  total: number
}
export type Role = 'owner' | 'admin' | 'member'
export interface Settings {
  name: string
  description: string
  max_members: number
  max_api_keys: number
  allow_member_key_creation: boolean
  daily_limit_usd?: number
  monthly_limit_usd?: number
}
export interface Team extends Settings {
  id: number
  status: string
  owner_user_id: number
  balance?: number
  frozen_balance?: number
  daily_usage_usd?: number
  monthly_usage_usd?: number
  created_at: string
  deleted_at?: string
}
export interface Summary
  extends Pick<
    Team,
    'id' | 'name' | 'description' | 'status' | 'balance' | 'allow_member_key_creation'
  > {
  my_role: Role
  member_count: number
  my_quota_used: number
  my_quota_limit: number
}
export type Detail = Team & Summary
export interface Member {
  user_id: number
  email?: string
  username: string
  role: Role
  status: string
  quota_limit: number
  quota_used: number
  joined_at: string
}
export interface Invite {
  id: number
  team_id: number
  team_name: string
  inviter_name?: string
  invite_type: string
  invitee_email?: string
  status: string
  expires_at: string
  role: Role
  used_count: number
  max_uses: number
}
export interface Preview
  extends Pick<Invite, 'team_id' | 'team_name' | 'inviter_name' | 'role' | 'expires_at'> {
  team_description: string
  valid: boolean
  invalid_reason?: string
  already_member?: boolean
}
export interface TeamKey {
  id: number
  name: string
  user_id: number
  key_prefix: string
  group_id: number | null
  status: string
  quota: number
  quota_used: number
  concurrency_limit: number
  expires_at?: string
  ip_whitelist?: string[]
  ip_blacklist?: string[]
  rate_limit_5h: number
  rate_limit_1d: number
  rate_limit_7d: number
}
interface Totals {
  requests: number
  actual_cost: number
  total_cost: number
  input_tokens: number
  output_tokens: number
  cache_tokens: number
}
export interface Usage extends Totals {
  start_date: string
  end_date: string
  members: (Totals & Pick<Member, 'user_id' | 'username' | 'email' | 'role' | 'status'>)[]
}
export interface TeamUsageRecord {
  id: number
  request_id: string
  user_id: number
  api_key_id: number
  model: string
  tokens: number
  actual_cost: number
  created_at: string
}
export interface TeamUsageFilters {
  start_date?: string
  end_date?: string
  model?: string
  user_id?: number
}
export interface Entry {
  id: number
  actor_user_id: number
  actor_username?: string
  action: string
  amount: number
  team_balance_after: number
  note: string
  created_at: string
  ref_id: string
}
async function get<T>(path: string, params?: object) {
  return (await http.get<T>(path, { params })).data
}
async function list<T>(path: string) {
  return (await get<{ items: T[] }>(path)).items ?? []
}
export const pageSize = 10
function pageOf<T>(path: string, page: number, params?: object) {
  return get<Page<T>>(path, { page, page_size: pageSize, ...params })
}
const inbox = '/teams/invitations'
export const teams = {
  mine: () => list<Summary>('/teams'),
  inbox: () => list<Invite>(`${inbox}/mine`),
  create: async (body: Settings) => (await http.post<Detail>('/teams', body)).data,
  preview: (token: string) => get<Preview>(`${inbox}/preview`, { token }),
  accept: async (token: string) =>
    (await http.post<Member & { team_id: number }>(`${inbox}/accept`, { token })).data,
  respond: (id: number, action: 'accept' | 'decline') => http.post(`${inbox}/${id}/${action}`),
  detail: (id: number) => get<Detail>(`/teams/${id}`),
  adminList: (page: number, search: string, status: string) =>
    pageOf<Team>('/admin/teams', page, { search, status }),
  adminDetail: (id: number) => get<Team>(`/admin/teams/${id}`),
}
// The two panels share reads, not grants: never fall back to an admin endpoint on denial.
export function teamScope(id: number, admin = false) {
  const base = `${admin ? '/admin' : ''}/teams/${id}`
  return {
    members: () => list<Member>(`${base}/members`),
    remove: (user: number) => http.delete(`${base}/members/${user}`),
    save: (body: object) => (admin ? http.put(base, body) : http.patch(base, body)),
    dissolve: () => http.delete(base),
    usage: (start_date?: string, end_date?: string) =>
      get<Usage>(`${base}/usage/summary`, { start_date, end_date }),
    requests: (page: number, filters: TeamUsageFilters) =>
      pageOf<TeamUsageRecord>(`${base}/usage`, page, filters),
    ledger: (page: number) => pageOf<Entry>(`${base}/${admin ? 'ledger' : 'wallet/ledger'}`, page),
    money: (
      action: 'deposit' | 'withdraw' | 'balance',
      body: { amount: number; ref_id: string; note: string },
    ) => http.post(`${base}/${admin ? 'balance' : `wallet/${action}`}`, body),
  }
}
export function workspace(id: number) {
  const base = `/teams/${id}`
  return {
    directory: () =>
      list<Pick<Member, 'user_id' | 'username' | 'role' | 'joined_at'>>(`${base}/members?view=directory`),
    update: (user: number, body: Pick<Member, 'status' | 'role' | 'quota_limit'>) =>
      http.patch(`${base}/members/${user}`, body),
    reset: (user: number) => http.post(`${base}/members/${user}/reset-quota`),
    invitations: (page: number) => pageOf<Invite>(`${base}/invitations`, page),
    invite: async (body: object) =>
      (await http.post<{ token: string; invitation: Invite }>(`${base}/invitations`, body)).data,
    revoke: (invite: number) => http.delete(`${base}/invitations/${invite}`),
    leave: () => http.post(`${base}/leave`),
    transfer: (target_user_id: number) => http.post(`${base}/transfer-ownership`, { target_user_id }),
    keys: (page: number, status?: string) => pageOf<TeamKey>(`${base}/api-keys`, page, { status }),
    createKey: async (body: object) =>
      (await http.post<{ key: string; api_key: TeamKey }>(`${base}/api-keys`, body)).data,
    editKey: (key: number, body: object) => http.put(`${base}/api-keys/${key}`, body),
    deleteKey: (key: number) => http.delete(`${base}/api-keys/${key}`),
  }
}
export const setTeamStatus = (id: number, status: string) =>
  http.post(`/admin/teams/${id}/status`, { status })
