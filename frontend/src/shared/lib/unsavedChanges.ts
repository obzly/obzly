import { App } from 'antd';
import { useEffect } from 'react';

let unsavedForms = 0;

/** Counts a form with unsaved changes until the returned function is called. */
export const markUnsaved = (): (() => void) => {
  unsavedForms++;
  return () => {
    unsavedForms--;
  };
};

/** While dirty, useConfirmLeave asks before going on, and so does the browser on a reload. */
export const useUnsavedChanges = (dirty: boolean): void => {
  useEffect(() => {
    if (!dirty) return;
    const unmark = markUnsaved();
    const ask = (event: BeforeUnloadEvent) => event.preventDefault();
    window.addEventListener('beforeunload', ask);
    return () => {
      unmark();
      window.removeEventListener('beforeunload', ask);
    };
  }, [dirty]);
};

type Confirm = ReturnType<typeof App.useApp>['modal']['confirm'];

/** Goes on right away, or after a yes when that would drop unsaved changes. */
export const leaveForm = (confirm: Confirm, go: () => void): void => {
  if (unsavedForms === 0) {
    go();
    return;
  }
  confirm({
    title: 'Discard your unsaved changes?',
    okText: 'Discard',
    okButtonProps: { danger: true },
    cancelText: 'Keep editing',
    onOk: go,
  });
};

export const useConfirmLeave = (): ((go: () => void) => void) => {
  const { modal } = App.useApp();
  return (go) => leaveForm(modal.confirm, go);
};
