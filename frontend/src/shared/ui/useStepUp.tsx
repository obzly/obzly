import { type JSX, useRef, useState } from 'react';

import { mfaApi } from '../../entity/users';
import { MFAConfirmModal } from './MFAConfirmModal';

export interface StepUpPrompt {
  title: string;
  /** What the code confirms, e.g. "creating the API key". */
  action: string;
  confirmText?: string;
  danger?: boolean;
}

/** Rejected by withStepUp when the user closes the code prompt. */
export class StepUpCancelledError extends Error {
  constructor() {
    super('Cancelled');
  }
}

export const isStepUpCancelled = (e: unknown): boolean => e instanceof StepUpCancelledError;

// The backend's ErrStepUpCodeRequired: the status said no MFA but the server wants a code.
const CODE_REQUIRED = 'MFA code required to confirm this action';

interface Pending {
  prompt: StepUpPrompt;
  run: (code: string) => Promise<void>;
  cancel: () => void;
}

/**
 * Step-up for sensitive actions: withStepUp runs action with the user's
 * authenticator code when they have MFA (prompting for it), else without one.
 * Render stepUpModal once in the component. A wrong code keeps the prompt open
 * with the error; closing it rejects with StepUpCancelledError.
 */
export const useStepUp = (): {
  withStepUp: <T>(prompt: StepUpPrompt, action: (mfaCode?: string) => Promise<T>) => Promise<T>;
  stepUpModal: JSX.Element | null;
} => {
  const [pending, setPending] = useState<Pending | null>(null);
  const mfaEnabled = useRef<Promise<boolean> | null>(null);

  const isMfaEnabled = (): Promise<boolean> => {
    mfaEnabled.current ??= mfaApi
      .getStatus()
      .then((status) => status.enabled)
      .catch(() => {
        mfaEnabled.current = null;
        return false;
      });
    return mfaEnabled.current;
  };

  const promptFor = <T,>(prompt: StepUpPrompt, action: (mfaCode?: string) => Promise<T>) =>
    new Promise<T>((resolve, reject) => {
      setPending({
        prompt,
        run: async (code) => {
          const result = await action(code);
          setPending(null);
          resolve(result);
        },
        cancel: () => {
          setPending(null);
          reject(new StepUpCancelledError());
        },
      });
    });

  const withStepUp = async <T,>(
    prompt: StepUpPrompt,
    action: (mfaCode?: string) => Promise<T>,
  ): Promise<T> => {
    if (await isMfaEnabled()) {
      return promptFor(prompt, action);
    }
    try {
      return await action(undefined);
    } catch (e) {
      if (e instanceof Error && e.message === CODE_REQUIRED) {
        mfaEnabled.current = Promise.resolve(true);
        return promptFor(prompt, action);
      }
      throw e;
    }
  };

  const stepUpModal = pending ? (
    <MFAConfirmModal
      open
      title={pending.prompt.title}
      description={`Enter your current 6-digit authenticator code to confirm ${pending.prompt.action}.`}
      confirmText={pending.prompt.confirmText}
      danger={pending.prompt.danger ?? false}
      onConfirm={pending.run}
      onCancel={pending.cancel}
    />
  ) : null;

  return { withStepUp, stepUpModal };
};
