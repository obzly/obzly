import type { UserRole } from './UserRole';

export interface ChangeUserRoleRequest {
  role: UserRole;
  /** Step-up code, required when the user has MFA enabled. */
  mfaCode?: string;
}
