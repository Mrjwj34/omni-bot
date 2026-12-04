import { api, ApiError, setUnauthorizedHandler } from '$lib/api';

class AuthStore {
	checked = $state(false);
	enabled = $state(false);
	authenticated = $state(false);
	submitting = $state(false);
	error = $state<string | null>(null);

	locked = $derived(this.checked && this.enabled && !this.authenticated);
	ready = $derived(this.checked && (!this.enabled || this.authenticated));

	constructor() {
		setUnauthorizedHandler(() => {
			if (this.enabled) {
				this.authenticated = false;
			} else {
				this.enabled = true;
				this.authenticated = false;
				this.checked = true;
			}
		});
	}

	async check(signal?: AbortSignal): Promise<void> {
		try {
			const res = await api.getAuthStatus({ signal });
			this.enabled = Boolean(res.enabled);
			this.authenticated = Boolean(res.authenticated);
			this.error = null;
		} catch (err) {
			if (err instanceof DOMException && err.name === 'AbortError') return;
			// Standalone/offline dev mode without backend auth endpoint stays open.
			this.enabled = false;
			this.authenticated = true;
		} finally {
			this.checked = true;
		}
	}

	async login(secret: string): Promise<boolean> {
		const trimmed = secret.trim();
		if (!trimmed) {
			this.error = '请输入访问密钥';
			return false;
		}
		this.submitting = true;
		this.error = null;
		try {
			const res = await api.login(trimmed);
			this.enabled = Boolean(res.enabled);
			this.authenticated = Boolean(res.authenticated);
			this.checked = true;
			return this.authenticated;
		} catch (err) {
			if (err instanceof ApiError) {
				this.error = err.message || '密钥错误';
			} else {
				this.error = '验证失败，请稍后重试';
			}
			return false;
		} finally {
			this.submitting = false;
		}
	}

	async logout(): Promise<void> {
		try {
			await api.logout();
		} catch {
			// Still lock locally even if network fails.
		}
		this.authenticated = false;
		this.error = null;
	}
}

export const auth = new AuthStore();
