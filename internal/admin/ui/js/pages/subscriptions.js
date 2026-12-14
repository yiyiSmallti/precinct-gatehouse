import { api, request } from '/admin/js/api.js';
import { store } from '/admin/js/store.js';
import { clear, closeDrawer, el, openDrawer, toast } from '/admin/js/ui.js';

const post = (action, data = {}) => request('POST', '/admin/api/subscriptions/' + action, data);
const button = (label, onClick, primary = false) => el('button', {
  type: 'button', className: primary ? 'btn btn-primary' : 'btn', onClick,
}, label);
const field = (label, control) => el('label', { className: 'field' },
  el('span', { className: 'field-label' }, label), control);
const stack = (...items) => el('div', {
  style: { display: 'flex', flexDirection: 'column', gap: '16px' },
}, ...items);
const hint = (text) => el('p', { className: 'field-hint' }, text);
const input = (props) => el('input', { className: 'input', ...props });

export function chooseProvider(manual, paint) {
  openDrawer({
    title: '添加模型渠道',
    body: stack(
      button('使用 ChatGPT 登录', () => openPlan(paint), true),
      hint('适用于本机个人网关。登录后选择账户可用的 GPT 模型。'),
      button('API Key / 自定义渠道', manual),
      hint('手动配置上游地址、模型、插件或本地服务。'),
    ),
  });
}

export async function unlinkPlan(p, paint) {
  if (store.isDirty()) return toast('请先应用或撤销待处理修改', 'warn');
  try {
    const result = await post('unlink', { name: p.name, previous: p.subscription, hash: store.baseHash });
    await store.refresh();
    paint();
    toast(result.warning || '已解除本机绑定', result.warning ? 'warn' : 'ok');
  } catch (e) { toast(e.message, 'err'); }
}

export async function openPlan(paint, old) {
  if (store.isDirty()) return toast('请先应用或撤销待处理修改', 'warn');
  const hash = store.baseHash;
  let id, timer;
  const name = input({ value: old?.name || '', placeholder: '渠道名称', readOnly: !!old });
  const select = el('select', { className: 'input', disabled: !!old });
  const status = el('div', { role: 'status', className: 'field-hint' });
  const choices = stack();
  const cancel = () => {
    clearTimeout(timer);
    if (id) post('cancel', { id }).catch(() => {});
    id = null;
  };
  const login = button('使用 ChatGPT 登录', async () => {
    cancel();
    clear(choices);
    login.disabled = save.disabled = true;
    status.textContent = '正在启动本机授权…';
    try {
      const result = await post('start', { kind: 'chatgpt', previous: old?.subscription });
      id = result.id;
      if (!status.isConnected) return cancel();
      const authorize = el('a', { href: result.url, target: '_blank', rel: 'noopener noreferrer' }, '打开官方授权页 ↗');
      status.replaceChildren('等待浏览器授权… ', authorize);
      authorize.click();
      while (status.isConnected && id) {
        await new Promise(resolve => { timer = setTimeout(resolve, 1800); });
        if (!status.isConnected || !id) return cancel();
        const data = await post('poll', { id });
        if (!data.models) continue;
        for (const m of data.models) {
          choices.append(el('label', null, el('input', {
            type: 'checkbox', value: m, checked: old?.models.includes(m) || false,
          }), ' ', m));
        }
        status.textContent = '登录成功，请选择模型。';
        save.disabled = false;
        return;
      }
    } catch (e) {
      status.textContent = e.message;
      cancel();
      login.disabled = false;
    }
  });
  const owner = select;
  const save = button('验证并应用', async () => {
    const selected = [...choices.querySelectorAll(':checked')].map(i => i.value);
    if (!name.value.trim() || !owner.value || !selected.length) {
      status.textContent = '请填写渠道名称、调用者、模型和授权信息。';
      return;
    }
    save.disabled = true;
    status.textContent = '正在验证首个模型…';
    try {
      const result = await post('save', {
        id, hash, kind: 'chatgpt',
        name: name.value.trim(), previous: old?.subscription,
        models: selected, owner: owner.value.trim(),
      });
      id = null;
      closeDrawer();
      await store.refresh();
      paint();
      toast(result.warning || '首个模型推理通过，渠道已应用', result.warning ? 'warn' : 'ok');
    } catch (e) {
      status.textContent = e.message;
      if (!status.isConnected) toast(e.message, 'err');
      save.disabled = false;
    }
  }, true);
  save.disabled = true;
  const body = stack(hint('正在读取调用者…'));
  openDrawer({ title: old ? '重新绑定账户' : 'ChatGPT 订阅',
    body, footer: save, onClose: cancel });
  try {
    const { mode } = await post('options');
    if (mode === 'org' || !['localhost', '127.0.0.1', '[::1]'].includes(location.hostname)) {
      body.replaceChildren(hint('该授权使用本机回调。请从运行个人网关的电脑使用本机地址访问，组织网关暂不支持。'));
      return;
    }
    const { keys } = await api.listKeys();
    select.append(el('option', { value: '' }, '请选择专属调用密钥'));
    for (const k of keys.filter(k => k.enabled)) {
      select.append(el('option', { value: 'key:' + k.id }, k.name + ' · ' + k.key_prefix));
    }
    if (old) select.value = old.owner;
    if (select.options.length === 1) status.textContent = '请先创建一把专属网关密钥。';
    const notice = hint('凭据保存在网关主机的系统钥匙串。验证首个模型会消耗少量套餐额度，通过后立即应用。');
    body.replaceChildren(field('渠道名称', name), field('仅允许此调用者使用', owner), hint('将使用个人 ChatGPT 套餐额度。完成授权后，请在五分钟内保存。'),
      el('a', { href: 'https://chatgpt.com/settings/usage', target: '_blank', rel: 'noopener noreferrer' }, '在 ChatGPT 查看用量与授权 ↗'),
      login, status, choices, notice);
  } catch (e) { body.replaceChildren(hint(e.message)); }
}
