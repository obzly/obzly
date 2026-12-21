// Saved Cost Explorer and Posture Trends views, kept per user on the control plane.
export type SavedViewKind = 'cost' | 'posture';

export interface SavedView<State = Record<string, unknown>> {
  id: string;
  kind: SavedViewKind;
  name: string;
  /** Shared views are read-only for everyone but their owner. */
  shared: boolean;
  /** The organization a shared view is shared with. */
  orgId?: string;
  orgName?: string;
  state: State;
  owner: string;
  mine: boolean;
  updatedAt: string;
}

export interface SavedViewList<State = Record<string, unknown>> {
  views: SavedView<State>[];
  defaultId: string | null;
  /** The organizations the user can share a view with. */
  shareOrgs: { id: string; name: string }[];
}

export interface SavedViewRequest<State = Record<string, unknown>> {
  kind: SavedViewKind;
  name: string;
  shared: boolean;
  /** Needed only when the user is in several organizations. */
  orgId?: string;
  state: State;
}
