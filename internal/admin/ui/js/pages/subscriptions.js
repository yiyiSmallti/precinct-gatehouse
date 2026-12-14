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
      hint('登录后选择 GPT 模型。组织模式下仅绑定订阅本人。'),
      button('使用 ZCode 登录（智谱 GLM Coding 套餐）', () => openZCode(paint)),
      hint('和 ZCode 客户端的登录一样：浏览器里完成授权，网关拿走套餐的 API key。'),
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
  let org = false;
  const member = input({ placeholder: 'org:租户/成员 ID', list: 'subscription-members', autocomplete: 'off', readOnly: !!old });
  const review = input({ placeholder: '订阅本人在 Gitea 的登录名', autocomplete: 'off' });
  const bot = el('input', { type: 'checkbox', checked: !!old?.review_login });
  const select = el('select', { className: 'input', disabled: !!old });
  const status = el('div', { role: 'status', className: 'field-hint' });
  const choices = stack();
  const cancel = () => {
    clearTimeout(timer);
    if (id) post('cancel', { id }).catch(() => {});
    id = null;
  };
  const login = button('使用 ChatGPT 登录', async () => {
    if (org && !/^org:[^/|\s]+\/[^/|\s]+$/.test(member.value.trim())) {
      status.textContent = '请指定订阅本人的组织成员 ID。';
      return;
    }
    if (org && bot.checked && !/^[a-z0-9][a-z0-9._-]{0,63}$/.test(review.value.trim().toLowerCase())) {
      status.textContent = '请填写本人的 Gitea 登录名。';
      return;
    }
    cancel();
    member.disabled = bot.disabled = review.disabled = true;
    clear(choices);
    login.disabled = save.disabled = true;
    status.textContent = '正在启动本机授权…';
    try {
      const result = await post('start', { kind: 'chatgpt', previous: old?.subscription,
        owner: owner.value.trim(), review: org && bot.checked ? review.value.trim().toLowerCase() : '' });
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
      login.disabled = member.disabled = review.disabled = false;
      bot.disabled = !bot.dataset.ready;
    }
  });
  let owner = select;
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
        review: org && bot.checked ? review.value.trim().toLowerCase() : '',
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
    const options = await post('options');
    const { mode } = options;
    org = mode === 'org';
    if (org) {
      if (location.hostname !== '127.0.0.1' || location.protocol !== 'http:') {
        body.replaceChildren(hint('请通过安全隧道在 http://127.0.0.1 的管理台登录，浏览器回调将复用这个端口。'));
        return;
      }
      owner = member;
      member.value = old?.owner || '';
      const members = el('datalist', { id: 'subscription-members' },
        ...(options.members || []).map(value => el('option', { value })));
      review.value = old?.review_login || '';
      const reviewer = field('仅审查此 Gitea 账号本人的 PR', review);
      const showReview = () => { reviewer.style.display = bot.checked ? '' : 'none'; };
      bot.onchange = showReview;
      if (options.review) bot.dataset.ready = '1';
      bot.disabled = !options.review;
      showReview();
      body.replaceChildren(field('渠道名称', name), field('订阅本人 · 组织成员 ID', member), members,
        hint('选择有调用记录的本人账号，或输入完整成员 ID。仅该成员的合规工作区可见，不加入公共路由组。'),
        el('label', null, bot, ' 允许本人的 Codex 审查 Bot 使用首个选中模型'), reviewer,
        !options.review ? hint('未配置审查服务公钥，Bot 未启用。') : null,
        hint('请由订阅本人在此浏览器授权。凭据加密存放在网关，验证首个模型会消耗订阅额度。'),
        login, status, choices);
      return;
    }
    if (!['localhost', '127.0.0.1', '[::1]'].includes(location.hostname)) {
      body.replaceChildren(hint('请从运行个人网关的电脑使用本机地址访问。'));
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

// openZCode signs in through ZCode (zcode.z.ai's cli/init and cli/poll, as
// the ZCode client and magpie do), which mints the account's GLM Coding Plan
// key; the channel is a plain key channel at BigModel's coding endpoint.
export async function openZCode(paint) {
  if (store.isDirty()) return toast('请先应用或撤销待处理修改', 'warn');
  const hash = store.baseHash;
  let id, timer;
  const name = input({ placeholder: '渠道名称' });
  const region = el('select', { className: 'input' },
    el('option', { value: 'zai_cn' }, 'Z.ai 中国（zchat.z.ai）'),
    el('option', { value: 'bigmodel' }, '智谱 BigModel'));
  const status = el('div', { role: 'status', className: 'field-hint' });
  const choices = stack();
  const cancel = () => {
    clearTimeout(timer);
    if (id) post('cancel', { id }).catch(() => {});
    id = null;
  };
  const save = button('验证并应用', async () => {
    const models = [...choices.querySelectorAll(':checked')].map(i => i.value);
    if (!name.value.trim() || !models.length) {
      status.textContent = '请填写渠道名称并选择模型。';
      return;
    }
    save.disabled = true;
    status.textContent = '正在验证首个模型…';
    try {
      const result = await post('save', { id, hash, kind: 'zcode', name: name.value.trim(), models });
      id = null;
      closeDrawer();
      await store.refresh();
      paint();
      toast(result.warning || '首个模型推理通过，渠道已应用', result.warning ? 'warn' : 'ok');
    } catch (e) {
      status.textContent = e.message;
      save.disabled = false;
    }
  }, true);
  save.disabled = true;
  const login = button('打开 ZCode 登录页', async () => {
    cancel();
    clear(choices);
    login.disabled = region.disabled = save.disabled = true;
    status.textContent = '正在启动 ZCode 登录…';
    try {
      const result = await post('start', { kind: 'zcode', login: region.value });
      id = result.id;
      if (!status.isConnected) return cancel();
      if (result.url) {
        const authorize = el('a', { href: result.url, target: '_blank', rel: 'noopener noreferrer' }, '打开 ZCode 登录页 ↗');
        status.replaceChildren('请在浏览器完成 ZCode 登录… ', authorize);
        authorize.click();
      } else {
        status.textContent = '请在浏览器完成 ZCode 登录…';
      }
      while (status.isConnected && id) {
        await new Promise(resolve => { timer = setTimeout(resolve, 1800); });
        if (!status.isConnected || !id) return cancel();
        const data = await post('poll', { id });
        if (!data.models) continue;
        for (const m of data.models) {
          choices.append(el('label', null, el('input', { type: 'checkbox', value: m, checked: true }), ' ', m));
        }
        status.textContent = '登录成功，请确认模型并保存。';
        save.disabled = false;
        return;
      }
    } catch (e) {
      status.textContent = e.message;
      cancel();
      login.disabled = region.disabled = false;
    }
  });
  openDrawer({
    title: 'ZCode 登录（智谱 GLM Coding 套餐）',
    body: stack(field('渠道名称', name), field('登录入口', region), login, status, choices),
    footer: save,
    onClose: cancel,
  });
}
