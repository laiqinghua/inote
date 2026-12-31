import './styles/index.css';
import { api, setUnauthorizedHandler } from './lib/api';
import { ApiError, friendlyError } from './lib/errors';
import { destroyLoginScreen, renderLoginScreen } from './ui/login';
import { initTheme } from './ui/theme';
import { initToasts, toast } from './ui/toast';
import { Workspace, type RecoveryDraft } from './ui/workspace';

initTheme();
initToasts(document.getElementById('toast-region'));
document.documentElement.classList.add('app');

const appRoot = document.getElementById('app');
if (!appRoot) throw new Error('missing #app root');

let workspace: Workspace | null = null;
let recovery: RecoveryDraft | null = null;
let booting = false;

function showLogin(opts: { notice?: string | null; error?: string | null } = {}): void {
  if (workspace) {
    workspace.destroy();
    workspace = null;
  }
  document.body.classList.remove('app-ready', 'overlay-open');
  renderLoginScreen(appRoot!, {
    notice: opts.notice ?? null,
    initialError: opts.error ?? null,
    onAuthenticated: () => {
      void openWorkspace();
    },
  });
}

function showBootSplash(): void {
  destroyLoginScreen();
  const splash = document.createElement('div');
  splash.className = 'boot-splash';
  splash.setAttribute('role', 'status');
  splash.setAttribute('aria-live', 'polite');
  const seal = document.createElement('span');
  seal.className = 'seal seal-lg';
  seal.setAttribute('aria-hidden', 'true');
  seal.textContent = '记';
  const text = document.createElement('p');
  text.className = 'boot-splash-text';
  text.textContent = '正在打开笔记本…';
  splash.append(seal, text);
  appRoot!.replaceChildren(splash);
}

async function openWorkspace(): Promise<void> {
  if (booting) return;
  booting = true;
  try {
    destroyLoginScreen();
    const existingRecovery = recovery;
    recovery = null;
    const ws = new Workspace(appRoot!, {
      initialRecovery: existingRecovery,
      onExit: (reason, leftover) => {
        if (workspace === ws) workspace = null;
        if (reason === 'logout') {
          recovery = null;
          showLogin({ notice: '已安全退出登录。' });
        } else {
          recovery = leftover;
          showLogin({ notice: '登录已过期，请重新输入访问令牌。未保存的修改会在登录后恢复。' });
        }
      },
    });
    workspace = ws;
    await ws.mount();
    if (workspace !== ws) return;
    document.body.classList.add('app-ready');
  } catch (err) {
    if (err instanceof ApiError && err.status === 401) return;
    workspace?.destroy();
    workspace = null;
    showLogin({ error: `无法打开笔记本：${friendlyError(err)}` });
  } finally {
    booting = false;
  }
}

/** Any authenticated request that returns 401 (expired/revoked session) sends the user back to login. */
setUnauthorizedHandler(() => {
  const current = workspace;
  if (!current) return;
  if (booting) return;
  const leftover = current.captureRecovery();
  recovery = leftover;
  workspace = null;
  current.destroy();
  if (leftover) {
    toast('登录已过期，未保存的修改已暂存，重新登录后会自动恢复。', 'warn');
  }
  showLogin({ notice: '登录已过期，请重新输入访问令牌。' });
});

async function boot(): Promise<void> {
  showBootSplash();
  try {
    const session = await api.getSession();
    if (session.authenticated) {
      await openWorkspace();
      return;
    }
    showLogin();
  } catch (err) {
    showLogin({ error: friendlyError(err) });
  }
}

void boot();
