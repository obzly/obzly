export interface UsersSettings {
  isAllowExternalRegistrations: boolean;
  isAllowMemberInvitations: boolean;
  isMemberAllowedToCreateProjects: boolean;
  /** Theme defaults for users who never picked one. */
  defaultThemeMode?: 'light' | 'dark' | 'system';
  defaultLightTheme?: string;
  defaultDarkTheme?: string;
  /** Off: everyone gets the default themes; users still pick the mode. */
  isUserThemeChoiceAllowed?: boolean;
  /** Read only: the first of RUM_PUBLIC_HOSTS, where websites load the RUM script from. */
  rumPublicHost?: string;
}
