import { LoadingOutlined } from '@ant-design/icons';
import { App as AntdApp, ConfigProvider, Spin, theme as antdTheme } from 'antd';
import { useEffect, useState } from 'react';
import { BrowserRouter, Route } from 'react-router';
import { Routes } from 'react-router';

import { mfaApi, userApi } from './entity/users';
import { AuthPageComponent } from './pages/AuthPageComponent';
import { accessTokenHelper, onSignOutElsewhere } from './shared/api';
import { SiteProvider } from './shared/site';
import { ThemeProvider, useTheme } from './shared/theme';
import { lazyComponent } from './shared/ui/lazyComponent';

// Loaded on demand so the sign-in page doesn't download the whole app.
const MainScreenComponent = lazyComponent(() => import('./widgets/main'), 'MainScreenComponent');
const MFAForcedSetupComponent = lazyComponent(
  () => import('./features/users/ui/MFAForcedSetupComponent'),
  'MFAForcedSetupComponent',
);
const OAuthCallbackPage = lazyComponent(
  () => import('./pages/OAuthCallbackPage'),
  'OAuthCallbackPage',
);
const OAuthConsentPage = lazyComponent(
  () => import('./pages/OAuthConsentPage'),
  'OAuthConsentPage',
);

function AppContent() {
  const [isAuthorized, setIsAuthorized] = useState(false);
  const [sessionChecked, setSessionChecked] = useState(false);
  // Checked here, not only at sign-in: an older token or a just-promoted admin
  // never goes through the sign-in MFA flow. undefined = not checked yet.
  const [mfaSetupRequired, setMfaSetupRequired] = useState<boolean | undefined>(undefined);

  const checkMfaGate = () => {
    if (!userApi.isAuthorized()) {
      setMfaSetupRequired(undefined);
      return;
    }

    mfaApi
      .getStatus()
      .then((status) =>
        setMfaSetupRequired(
          status.required && !status.enabled && !status.satisfiedByIdentityProvider,
        ),
      )
      .catch(() => setMfaSetupRequired(false));
  };

  useEffect(() => {
    let cancelled = false;
    // The access token lives in memory only: a page load restores it from the
    // refresh cookie, retrying while the server is unreachable.
    const restore = () => {
      userApi.restoreSession().then((result) => {
        if (cancelled) return;
        if (result === 'unavailable') {
          setTimeout(restore, 5000);
          return;
        }
        const isAuthorized = userApi.isAuthorized();
        setIsAuthorized(isAuthorized);
        setSessionChecked(true);
        if (isAuthorized) {
          checkMfaGate();
        }
      });
    };
    restore();

    onSignOutElsewhere(() => {
      accessTokenHelper.cleanAccessToken();
      window.location.reload();
    });

    userApi.addAuthListener(() => {
      const authorized = userApi.isAuthorized();
      setIsAuthorized(authorized);
      if (authorized) {
        checkMfaGate();
      } else {
        setMfaSetupRequired(undefined);
      }
    });
    return () => {
      cancelled = true;
    };
  }, []);

  const showMfaGate = isAuthorized && mfaSetupRequired === true;
  const { theme, definition } = useTheme();

  return (
    <ConfigProvider
      theme={{
        token: {
          fontFamily: "'Jost Variable', system-ui, -apple-system, 'Segoe UI', Roboto, sans-serif",
          borderRadius: 8,
          borderRadiusLG: 14,
          // Per-theme surfaces; keep in step with the theme's colours in index.css.
          ...definition.antd,
        },
        algorithm: theme === 'dark' ? antdTheme.darkAlgorithm : antdTheme.defaultAlgorithm,
      }}
    >
      {/* One failing backend can make many components error at once; cap the stack. */}
      <AntdApp message={{ maxCount: 3 }}>
        {!sessionChecked ? (
          <div className="flex h-screen items-center justify-center">
            <Spin indicator={<LoadingOutlined spin />} />
          </div>
        ) : showMfaGate ? (
          <MFAForcedSetupComponent onEnabled={() => setMfaSetupRequired(false)} />
        ) : (
          <BrowserRouter>
            <Routes>
              <Route path="/auth/callback" element={<OAuthCallbackPage />} />
              <Route
                path="/oauth/authorize"
                element={<OAuthConsentPage isAuthorized={isAuthorized} />}
              />
              <Route
                path="/"
                element={
                  !isAuthorized ? (
                    <AuthPageComponent />
                  ) : (
                    <SiteProvider>
                      <MainScreenComponent />
                    </SiteProvider>
                  )
                }
              />
            </Routes>
          </BrowserRouter>
        )}
      </AntdApp>
    </ConfigProvider>
  );
}

function App() {
  return (
    <ThemeProvider>
      <AppContent />
    </ThemeProvider>
  );
}

export default App;
