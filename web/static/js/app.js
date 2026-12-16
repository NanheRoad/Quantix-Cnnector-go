import { setupBackup } from './backup.js';
const initialKey = new URLSearchParams(location.search).get('api_key');
if (initialKey !== null) localStorage.setItem('quantix_api_key', initialKey);
const API_KEY = localStorage.getItem('quantix_api_key') || 'quantix-dev-key';
const BASE = `${location.protocol}//${location.host}`;
document.getElementById('backend-url').textContent = BASE;

const state = {
  activeTab: 'dashboard',
  dashboardStore: {},
  health: null,
  ws: null,
  protocols: [],
  devices: [],
  controlManualSteps: [],
  printAgent: { config: null, status: null, jobs: [], events: [], dirty: false, candidates: [] },
  serialSeq: 0,
  serialLogs: [],
  protocolEditors: {
    new: { syncingFromTemplate: false, syncingFromFields: false, lastAnalysis: null, highlightLine: null, lineCount: 0 },
    edit: { syncingFromTemplate: false, syncingFromFields: false, lastAnalysis: null, highlightLine: null, lineCount: 0 },
  },
};

const STATUS_TEXT = {
  online: '在线',
  offline: '离线',
  error: '异常',
};

const PROTOCOL_TYPE_TEXT = {
  modbus_tcp: 'Modbus TCP',
  modbus_rtu: 'Modbus RTU',
  mqtt: 'MQTT',
  serial: '串口',
  tcp: 'TCP',
};

const PROTOCOL_DESC_TEXT = {
  'Standard Modbus TCP scale template': '标准 Modbus TCP 称重模板',
  'MQTT push weight data': 'MQTT 推送称重数据模板',
  'TSC serial print template': 'TSC 串口打印模板',
  'TSC tcp print template': 'TSC TCP 打印模板',
  'Serial scanner line mode': '串口扫码枪行模式模板',
  'Serial board polling template': '串口看板轮询模板',
};

const ALLOWED_PROTOCOL_TYPES = new Set(['modbus_tcp', 'modbus_rtu', 'mqtt', 'serial', 'tcp', 'modbus']);
const ALLOWED_TRIGGERS = new Set(['poll', 'manual', 'setup', 'event']);
const ALLOWED_PARSE_TYPES = new Set(['expression', 'regex', 'substring', 'struct']);

function el(id) { return document.getElementById(id); }
function pretty(v) { return JSON.stringify(v, null, 2); }
function decodeBase64Text(v) {
  try {
    const binary = atob(String(v || ''));
    const bytes = new Uint8Array(binary.length);
    for (let i = 0; i < binary.length; i += 1) bytes[i] = binary.charCodeAt(i);
    return new TextDecoder('utf-8', { fatal: false }).decode(bytes);
  } catch {
    return null;
  }
}
function withDecodedRawPayload(result) {
  if (!result || typeof result !== 'object' || Array.isArray(result)) return result;
  const out = JSON.parse(JSON.stringify(result));
  const payload = out?.output?.raw_payload;
  if (typeof payload === 'string' && payload.trim() !== '') {
    const text = decodeBase64Text(payload);
    if (text != null) {
      out.output.raw_payload_text = text;
      out.output.raw_payload_escaped = JSON.stringify(text).slice(1, -1);
    }
  }
  return out;
}
function pad2(v) { return String(v).padStart(2, '0'); }
function pad3(v) { return String(v).padStart(3, '0'); }
function formatTimestamp(raw) {
  if (!raw) return '-';
  const d = new Date(raw);
  if (Number.isNaN(d.getTime())) return String(raw);
  if (d.getFullYear() <= 1) return '-';
  const y = d.getFullYear();
  const m = pad2(d.getMonth() + 1);
  const day = pad2(d.getDate());
  const hh = pad2(d.getHours());
  const mm = pad2(d.getMinutes());
  const ss = pad2(d.getSeconds());
  const ms = pad3(d.getMilliseconds());
  return `${y}年${m}月${day}日 ${hh}时${mm}分${ss}秒${ms}毫秒`;
}
function formatDurationMS(value) {
  const n = Number(value || 0);
  if (!Number.isFinite(n) || n <= 0) return '-';
  if (n < 1000) return `${Math.round(n)} ms`;
  return `${(n / 1000).toFixed(2)} s`;
}
function safeParseJSON(text, fallback) {
  try {
    const v = JSON.parse(text || '');
    return v;
  } catch {
    return fallback;
  }
}

async function pickLocalFile(title, filter) {
  const result = await api('/api/local-files/pick', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ title, filter }),
  });
  return result.path || '';
}

function normalizeTemplateVarDefault(def) {
  if (def === null || def === undefined) return '';
  return def;
}

function buildTemplateDefaultVars(template) {
  const vars = {};
  const list = Array.isArray(template?.variables) ? template.variables : [];
  list.forEach(item => {
    if (!item || typeof item !== 'object' || Array.isArray(item)) return;
    const name = String(item.name || '').trim();
    if (!name) return;
    vars[name] = normalizeTemplateVarDefault(item.default);
  });
  return vars;
}

function mergeTemplateVars(defaultVars, currentVars) {
  const merged = { ...defaultVars };
  if (!currentVars || typeof currentVars !== 'object' || Array.isArray(currentVars)) return merged;
  Object.keys(currentVars).forEach(k => {
    if (Object.prototype.hasOwnProperty.call(defaultVars, k)) {
      merged[k] = currentVars[k];
    }
  });
  return merged;
}

function buildConnectionDefaultParams(protocolTypeRaw) {
  const protocolType = String(protocolTypeRaw || '').trim().toLowerCase();
  if (protocolType === 'serial' || protocolType === 'modbus_rtu') {
    return {
      port: 'COM3',
      baudrate: 9600,
      bytesize: 8,
      parity: 'N',
      stopbits: 1,
      timeout: 1.0,
    };
  }
  if (protocolType === 'mqtt') {
    return {
      host: '127.0.0.1',
      port: 1883,
      username: '',
      password: '',
    };
  }
  if (protocolType === 'modbus_tcp' || protocolType === 'tcp' || protocolType === 'modbus') {
    return {
      host: '127.0.0.1',
      port: 502,
      timeout: 1.0,
    };
  }
  return {};
}

async function fetchProtocolByID(protocolID) {
  const id = Number(protocolID || 0);
  if (!id) return null;
  const inList = state.protocols.find(p => Number(p.id) === id);
  if (inList && typeof inList === 'object') return inList;
  const detail = await api(`/api/protocols/${id}`);
  return detail || null;
}

async function applyDeviceTemplateDefaults(kind) {
  const selectID = kind === 'new' ? 'new-device-protocol' : 'edit-device-protocol';
  const connID = kind === 'new' ? 'new-device-conn' : 'edit-device-conn';
  const varsID = kind === 'new' ? 'new-device-vars' : 'edit-device-vars';
  const resultID = kind === 'new' ? 'create-device-result' : 'update-device-result';
  const protocolID = Number(el(selectID).value || 0);
  if (!protocolID) return;
  try {
    const protocol = await fetchProtocolByID(protocolID);
    const template = protocol?.template || {};
    const protocolType = protocol?.protocol_type || template?.protocol_type || '';
    const connDefaults = buildConnectionDefaultParams(protocolType);
    const defaults = buildTemplateDefaultVars(template);
    const current = safeParseJSON(el(varsID).value, {});
    const merged = mergeTemplateVars(defaults, current);
    el(connID).value = pretty(connDefaults);
    el(varsID).value = pretty(merged);
    el(resultID).textContent = '';
  } catch (e) {
    el(resultID).className = 'err';
    el(resultID).textContent = `加载模板默认配置失败: ${e.message}`;
  }
}

function parseJSONOrThrow(text, fieldName) {
  try {
    return JSON.parse(text || '');
  } catch (e) {
    throw new Error(`${fieldName} 不是合法 JSON: ${e.message}`);
  }
}

function formatWeightValue(value, decimals) {
  const n = Number(value);
  if (!Number.isFinite(n)) return value ?? '--';
  if (decimals == null) return `${n}`;
  const d = Number(decimals);
  if (!Number.isFinite(d)) return `${n}`;
  const fixed = Math.max(0, Math.min(6, Math.trunc(d)));
  return n.toFixed(fixed);
}

function resolveWeightDecimals(rt) {
  if (!rt || typeof rt !== 'object') return null;
  const direct = rt.decimals;
  if (Number.isFinite(Number(direct))) return Number(direct);
  const payload = rt.payload || {};
  if (Number.isFinite(Number(payload.decimals))) return Number(payload.decimals);
  const raw = typeof payload.raw_payload === 'string' ? payload.raw_payload : '';
  if (raw) {
    const match = raw.match(/[-+]?[0-9]+(?:\.([0-9]+))?/);
    if (match && match[1]) return match[1].length;
  }
  return null;
}

function protocolFieldRefs(kind) {
  const template = el(`${kind}-protocol-template`);
  return {
    name: el(`${kind}-protocol-name`),
    desc: el(`${kind}-protocol-desc`),
    type: el(`${kind}-protocol-type`),
    template,
    syntax: el(`${kind}-protocol-template-syntax`),
    gutter: el(`${kind}-protocol-template-gutter`),
    status: el(`${kind}-protocol-template-status`),
    errors: el(`${kind}-protocol-template-errors`),
    wrap: template ? template.closest('.json-editor-wrap') : null,
  };
}

function buildProtocolEditorObject(kind) {
  const refs = protocolFieldRefs(kind);
  return {
    name: refs.name.value || '',
    description: refs.desc.value || '',
    protocol_type: refs.type.value || '',
  };
}

function setProtocolEditorText(kind, text, options = {}) {
  const refs = protocolFieldRefs(kind);
  const editorState = state.protocolEditors[kind];
  const preserveScroll = Boolean(options.preserveScroll);
  const nextText = String(text ?? '');
  if (refs.template.value === nextText) {
    renderProtocolEditorVisual(kind, editorState.highlightLine);
    return;
  }
  refs.template.value = nextText;
  if (!preserveScroll) refs.template.scrollTop = 0;
  editorState.lineCount = 0;
}

function escapeHTML(text) {
  return String(text)
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;');
}

function highlightJSON(text) {
  const src = String(text ?? '');
  if (!src) return ' ';
  const tokenRe = /("(?:\\u[\da-fA-F]{4}|\\[^u]|[^\\"])*"(\s*:)?|\btrue\b|\bfalse\b|\bnull\b|-?\d+(?:\.\d+)?(?:[eE][+\-]?\d+)?|[{}\[\],:])/g;
  let out = '';
  let last = 0;
  let m;
  while ((m = tokenRe.exec(src)) !== null) {
    const idx = m.index;
    if (idx > last) out += escapeHTML(src.slice(last, idx));
    const token = m[0];
    let cls = 'json-token-invalid';
    if (token[0] === '"') cls = m[2] ? 'json-token-key' : 'json-token-string';
    else if (token === 'true' || token === 'false') cls = 'json-token-bool';
    else if (token === 'null') cls = 'json-token-null';
    else if (/^-?\d/.test(token)) cls = 'json-token-number';
    else cls = 'json-token-punc';
    out += `<span class="${cls}">${escapeHTML(token)}</span>`;
    last = idx + token.length;
  }
  if (last < src.length) out += escapeHTML(src.slice(last));
  return out;
}

function posToLineCol(text, pos) {
  const safePos = Math.max(0, Math.min(Number(pos) || 0, text.length));
  const lines = text.slice(0, safePos).split('\n');
  return { line: lines.length, col: lines[lines.length - 1].length + 1 };
}

function lineColToPos(text, line, col) {
  const rows = text.split('\n');
  const targetLine = Math.max(1, Math.min(Number(line) || 1, rows.length));
  const targetCol = Math.max(1, Number(col) || 1);
  let idx = 0;
  for (let i = 1; i < targetLine; i += 1) idx += rows[i - 1].length + 1;
  idx += Math.min(targetCol - 1, rows[targetLine - 1].length);
  return idx;
}

function focusEditorAt(textarea, line, col) {
  const pos = lineColToPos(textarea.value, line, col);
  textarea.focus();
  textarea.setSelectionRange(pos, pos);
}

function parseJSONDetailed(text) {
  try {
    return { ok: true, value: JSON.parse(text) };
  } catch (e) {
    const msg = String(e?.message || 'JSON 语法错误');
    let line = 1;
    let col = 1;
    let index = -1;
    let m = msg.match(/position\s+(\d+)/i);
    if (m) {
      index = Number(m[1]);
      const lc = posToLineCol(text, index);
      line = lc.line;
      col = lc.col;
    } else {
      m = msg.match(/line\s+(\d+)\s+column\s+(\d+)/i);
      if (m) {
        line = Number(m[1]);
        col = Number(m[2]);
      }
    }
    return { ok: false, error: { message: msg, line, col, index } };
  }
}

function validateProtocolTemplate(template) {
  const diagnostics = [];
  if (!template || typeof template !== 'object' || Array.isArray(template)) {
    diagnostics.push({ level: 'error', message: '模板 JSON 顶层必须是对象', path: '$' });
    return diagnostics;
  }
  const protocolType = String(template.protocol_type || '').trim().toLowerCase();
  if (!protocolType) {
    diagnostics.push({ level: 'error', message: '缺少 protocol_type', path: '$.protocol_type' });
  } else if (!ALLOWED_PROTOCOL_TYPES.has(protocolType)) {
    diagnostics.push({ level: 'error', message: `protocol_type 不合法: ${protocolType}`, path: '$.protocol_type' });
  }
  const steps = Array.isArray(template.steps) ? template.steps : [];
  const setupSteps = Array.isArray(template.setup_steps) ? template.setup_steps : [];
  const messageHandler = template.message_handler;
  if (steps.length === 0 && setupSteps.length === 0 && !messageHandler) {
    diagnostics.push({ level: 'warn', message: '未配置 steps/setup_steps/message_handler，模板不会执行任何动作', path: '$' });
  }
  const idSet = new Set();
  steps.forEach((step, i) => {
    const path = `$.steps[${i}]`;
    if (!step || typeof step !== 'object' || Array.isArray(step)) {
      diagnostics.push({ level: 'error', message: '步骤必须是对象', path });
      return;
    }
    const stepID = String(step.id || '').trim();
    if (!stepID) {
      diagnostics.push({ level: 'error', message: '步骤缺少 id', path: `${path}.id` });
    } else if (idSet.has(stepID)) {
      diagnostics.push({ level: 'error', message: `步骤 id 重复: ${stepID}`, path: `${path}.id` });
    } else {
      idSet.add(stepID);
    }
    const trigger = String(step.trigger || 'poll').trim().toLowerCase();
    if (!ALLOWED_TRIGGERS.has(trigger)) {
      diagnostics.push({ level: 'error', message: `trigger 不合法: ${trigger}`, path: `${path}.trigger` });
    }
    const action = String(step.action || '').trim();
    if (!action) {
      diagnostics.push({ level: 'error', message: '步骤缺少 action', path: `${path}.action` });
    }
    if (step.parse && typeof step.parse === 'object' && !Array.isArray(step.parse)) {
      const parseType = String(step.parse.type || '').trim().toLowerCase();
      if (!parseType || !ALLOWED_PARSE_TYPES.has(parseType)) {
        diagnostics.push({ level: 'error', message: `parse.type 不支持: ${parseType || '-'}`, path: `${path}.parse.type` });
      }
    }
    if (/^(modbus\.write|mqtt\.publish|serial\.send|tcp\.send)/.test(action) && trigger !== 'manual') {
      diagnostics.push({ level: 'warn', message: `写操作建议使用 manual trigger: ${action}`, path: `${path}.trigger` });
    }
  });
  if (protocolType === 'mqtt' && (!messageHandler || typeof messageHandler !== 'object')) {
    diagnostics.push({ level: 'warn', message: 'MQTT 模板建议配置 message_handler 处理推送数据', path: '$.message_handler' });
  }
  return diagnostics;
}

function tryLocatePath(text, path) {
  if (!path || path === '$') return null;
  const keyMatch = path.match(/\.([a-zA-Z0-9_]+)$/);
  if (!keyMatch) return null;
  const needle = `"${keyMatch[1]}"`;
  const idx = text.indexOf(needle);
  if (idx < 0) return null;
  return posToLineCol(text, idx);
}

function getEditorLineHeight(textarea) {
  const lh = parseFloat(getComputedStyle(textarea).lineHeight);
  return Number.isFinite(lh) && lh > 0 ? lh : 19;
}

function renderProtocolGutter(kind, highlightLine) {
  const refs = protocolFieldRefs(kind);
  const editorState = state.protocolEditors[kind];
  const lineCount = Math.max(1, refs.template.value.split('\n').length);
  if (editorState.lineCount !== lineCount) {
    const nums = [];
    for (let i = 1; i <= lineCount; i += 1) {
      nums.push(`<div class="json-gutter-line${highlightLine === i ? ' err' : ''}" data-line="${i}">${i}</div>`);
    }
    refs.gutter.innerHTML = nums.join('');
    editorState.lineCount = lineCount;
  } else {
    refs.gutter.querySelectorAll('.json-gutter-line').forEach(node => {
      node.classList.toggle('err', Number(node.dataset.line) === highlightLine);
    });
  }
  refs.gutter.style.transform = `translateY(${-refs.template.scrollTop}px)`;
}

function renderProtocolSyntax(kind) {
  const refs = protocolFieldRefs(kind);
  if (!refs.syntax) return;
  refs.syntax.innerHTML = highlightJSON(refs.template.value || '');
  refs.syntax.style.transform = `translateY(${-refs.template.scrollTop}px)`;
}

function renderProtocolTextareaHighlight(kind, highlightLine) {
  const refs = protocolFieldRefs(kind);
  const ta = refs.template;
  if (!highlightLine) {
    ta.style.backgroundImage = 'none';
    return;
  }
  const styles = getComputedStyle(ta);
  const lineHeight = getEditorLineHeight(ta);
  const padTop = parseFloat(styles.paddingTop) || 0;
  const top = padTop + (highlightLine - 1) * lineHeight - ta.scrollTop;
  const bottom = top + lineHeight;
  if (bottom < 0 || top > ta.clientHeight) {
    ta.style.backgroundImage = 'none';
    return;
  }
  const topPx = Math.max(0, top);
  const bottomPx = Math.min(ta.clientHeight, bottom);
  ta.style.backgroundImage = `linear-gradient(to bottom,
    transparent 0,
    transparent ${topPx}px,
    rgba(180, 35, 44, 0.14) ${topPx}px,
    rgba(180, 35, 44, 0.14) ${bottomPx}px,
    transparent ${bottomPx}px
  )`;
  ta.style.backgroundRepeat = 'no-repeat';
}

function renderProtocolEditorVisual(kind, highlightLine) {
  renderProtocolSyntax(kind);
  renderProtocolGutter(kind, highlightLine);
  renderProtocolTextareaHighlight(kind, highlightLine);
}

function renderProtocolDiagnostics(kind, analysis) {
  const refs = protocolFieldRefs(kind);
  const editorState = state.protocolEditors[kind];
  refs.errors.innerHTML = '';
  refs.status.className = 'editor-status';

  const actionBtn = kind === 'new' ? el('create-protocol-btn') : el('update-protocol-btn');
  let hasHardError = false;
  let highlightLine = null;

  if (!analysis.ok) {
    hasHardError = true;
    highlightLine = analysis.error.line || 1;
    refs.status.classList.add('err');
    refs.status.textContent = `JSON 语法错误（第 ${analysis.error.line} 行，第 ${analysis.error.col} 列）：${analysis.error.message}`;
    const li = document.createElement('li');
    li.textContent = `语法错误 @ ${analysis.error.line}:${analysis.error.col}`;
    li.addEventListener('click', () => focusEditorAt(refs.template, analysis.error.line, analysis.error.col));
    refs.errors.appendChild(li);
  } else {
    const diags = analysis.diagnostics || [];
    const hardCount = diags.filter(d => d.level === 'error').length;
    const warnCount = diags.filter(d => d.level === 'warn').length;
    hasHardError = hardCount > 0;
    if (hardCount > 0) {
      refs.status.classList.add('err');
      refs.status.textContent = `JSON 诊断：${hardCount} 个错误，${warnCount} 个警告`;
    } else {
      refs.status.classList.add('ok');
      refs.status.textContent = `JSON 诊断：通过（${warnCount} 个警告）`;
    }
    diags.forEach(d => {
      const li = document.createElement('li');
      if (d.level === 'warn') li.className = 'warn';
      const located = tryLocatePath(refs.template.value, d.path);
      if (located) {
        if (!highlightLine && d.level === 'error') highlightLine = located.line;
        li.textContent = `${d.level === 'error' ? '错误' : '警告'} ${d.path} @ ${located.line}:${located.col} - ${d.message}`;
        li.addEventListener('click', () => focusEditorAt(refs.template, located.line, located.col));
      } else {
        li.textContent = `${d.level === 'error' ? '错误' : '警告'} ${d.path} - ${d.message}`;
      }
      refs.errors.appendChild(li);
    });
  }
  editorState.highlightLine = highlightLine;
  actionBtn.disabled = hasHardError;
  renderProtocolEditorVisual(kind, highlightLine);
}

function analyzeProtocolEditor(kind) {
  const refs = protocolFieldRefs(kind);
  const parsed = parseJSONDetailed(refs.template.value || '{}');
  if (!parsed.ok) return parsed;
  if (!parsed.value || typeof parsed.value !== 'object' || Array.isArray(parsed.value)) {
    return { ok: true, value: parsed.value, diagnostics: [{ level: 'error', message: '模板 JSON 顶层必须是对象', path: '$' }] };
  }
  return { ok: true, value: parsed.value, diagnostics: validateProtocolTemplate(parsed.value) };
}

function syncProtocolFieldsFromTemplate(kind, template) {
  const editorState = state.protocolEditors[kind];
  if (editorState.syncingFromFields) return;
  const refs = protocolFieldRefs(kind);
  editorState.syncingFromTemplate = true;
  const nextName = String(template?.name || '');
  const nextDesc = String(template?.description || '');
  if (refs.name.value !== nextName) refs.name.value = nextName;
  if (refs.desc.value !== nextDesc) refs.desc.value = nextDesc;
  const templateType = String(template?.protocol_type || '').trim();
  if (kind === 'new') {
    if ([...refs.type.options].some(o => o.value === templateType) && refs.type.value !== templateType) refs.type.value = templateType;
  } else {
    if (refs.type.value !== templateType) refs.type.value = templateType;
  }
  editorState.syncingFromTemplate = false;
}

function onProtocolTemplateInput(kind) {
  const editorState = state.protocolEditors[kind];
  if (editorState.syncingFromFields) return;
  const analysis = analyzeProtocolEditor(kind);
  editorState.lastAnalysis = analysis;
  if (analysis.ok && analysis.value && typeof analysis.value === 'object' && !Array.isArray(analysis.value)) {
    syncProtocolFieldsFromTemplate(kind, analysis.value);
  }
  renderProtocolDiagnostics(kind, analysis);
}

function syncProtocolTemplateFromFields(kind) {
  const editorState = state.protocolEditors[kind];
  if (editorState.syncingFromTemplate) return;
  const refs = protocolFieldRefs(kind);
  const parsed = parseJSONDetailed(refs.template.value || '{}');
  const obj = parsed.ok && parsed.value && typeof parsed.value === 'object' && !Array.isArray(parsed.value)
    ? parsed.value
    : buildProtocolEditorObject(kind);
  editorState.syncingFromFields = true;
  obj.name = refs.name.value;
  obj.description = refs.desc.value;
  obj.protocol_type = refs.type.value;
  setProtocolEditorText(kind, pretty(obj));
  editorState.syncingFromFields = false;
  onProtocolTemplateInput(kind);
}

function formatProtocolTemplate(kind) {
  const refs = protocolFieldRefs(kind);
  const parsed = parseJSONDetailed(refs.template.value || '{}');
  if (!parsed.ok) {
    renderProtocolDiagnostics(kind, parsed);
    return;
  }
  setProtocolEditorText(kind, pretty(parsed.value), { preserveScroll: false });
  onProtocolTemplateInput(kind);
}

function getProtocolPayload(kind) {
  const refs = protocolFieldRefs(kind);
  syncProtocolTemplateFromFields(kind);
  const analysis = analyzeProtocolEditor(kind);
  renderProtocolDiagnostics(kind, analysis);
  if (!analysis.ok) {
    throw new Error(`模板 JSON 语法错误（第 ${analysis.error.line} 行，第 ${analysis.error.col} 列）`);
  }
  const hard = (analysis.diagnostics || []).find(d => d.level === 'error');
  if (hard) throw new Error(`模板校验失败：${hard.message}`);
  return {
    name: refs.name.value,
    description: refs.desc.value,
    protocol_type: refs.type.value,
    template: analysis.value,
  };
}

function initProtocolEditors() {
  setProtocolEditorText('new', pretty(buildProtocolEditorObject('new')));
  onProtocolTemplateInput('new');
  renderProtocolEditorVisual('new', state.protocolEditors.new.highlightLine);
  setProtocolEditorText('edit', '{}');
  renderProtocolEditorVisual('edit', null);
  el('edit-protocol-template-status').className = 'editor-status';
  el('edit-protocol-template-status').textContent = 'JSON 诊断：请选择协议';
  el('edit-protocol-template-errors').innerHTML = '';
  el('update-protocol-btn').disabled = true;
  setupProtocolEditorResizeObserver('new');
  setupProtocolEditorResizeObserver('edit');
}

function setupProtocolEditorResizeObserver(kind) {
  const refs = protocolFieldRefs(kind);
  const editorState = state.protocolEditors[kind];
  if (!refs.wrap || editorState.resizeObserverAttached) return;
  const onResize = () => renderProtocolEditorVisual(kind, editorState.highlightLine);
  if (typeof ResizeObserver === 'function') {
    const observer = new ResizeObserver(onResize);
    observer.observe(refs.wrap);
    editorState.resizeObserver = observer;
  } else {
    window.addEventListener('resize', onResize);
  }
  editorState.resizeObserverAttached = true;
}

function protocolTypeText(type) {
  const key = String(type || '').trim().toLowerCase();
  return PROTOCOL_TYPE_TEXT[key] || type || '-';
}

function protocolDescText(desc) {
  const text = String(desc || '').trim();
  if (!text) return '-';
  return PROTOCOL_DESC_TEXT[text] || text;
}

async function api(path, options = {}, rawText = false) {
  const headers = { 'X-API-Key': API_KEY, ...(options.headers || {}) };
  const resp = await fetch(`${BASE}${path}`, { ...options, headers });
  if (rawText === 'blob' && resp.ok) return resp.blob();
  const text = await resp.text();
  if (rawText && resp.ok) return text;
  let data = {};
  try { data = text ? JSON.parse(text) : {}; } catch { data = { raw: text }; }
  if (!resp.ok) {
    const detail = data?.detail || data?.error || `${resp.status}`;
    throw new Error(detail);
  }
  return data;
}

function setupTabs() {
  document.querySelectorAll('.tab-btn').forEach(btn => {
    btn.addEventListener('click', () => switchTab(btn.dataset.tab));
  });
}

function switchTab(tab) {
  state.activeTab = tab;
  document.querySelectorAll('.tab-btn').forEach(btn => btn.classList.toggle('active', btn.dataset.tab === tab));
  document.querySelectorAll('.page').forEach(page => page.classList.toggle('active', page.id === `page-${tab}`));
  if (tab === 'dashboard') openDashboardWS();
  else closeDashboardWS();
  refreshCurrentTab();
}

function statusBadge(status) {
  const cls = status === 'online' ? 'online' : status === 'error' ? 'error' : 'offline';
  return `<span class="badge ${cls}">${STATUS_TEXT[status] || status || '未知'}</span>`;
}

function mergeDashboard(payload) {
  const id = payload.device_id;
  if (!id) return;
  const existing = state.dashboardStore[id] || {};
  state.dashboardStore[id] = {
    ...existing,
    runtime: { ...(existing.runtime || {}), ...payload },
    id,
    name: payload.device_name || existing.name || `#${id}`,
    device_code: payload.device_code || existing.device_code,
    device_category: payload.device_category || existing.device_category || 'weight',
  };
}

function renderDashboard() {
  const container = el('dashboard-cards');
  const cards = Object.values(state.dashboardStore)
    .sort((a, b) => (a.id || 0) - (b.id || 0))
    .map(item => {
      const rt = item.runtime || {};
      const payload = rt.payload || {};
      let metric = `${formatWeightValue(rt.weight, resolveWeightDecimals(rt))} ${rt.unit || 'kg'}`;
      let extra = '-';
      if (item.device_category === 'printer_tsc') {
        metric = `打印回执: ${payload.print_ack ?? '--'}`;
        extra = `任务ID: ${payload.job_id ?? '-'}`;
      } else if (item.device_category === 'scanner') {
        metric = `条码: ${payload.barcode ?? '--'}`;
        extra = `码制: ${payload.symbology ?? '-'} | 去重: ${payload.deduped ? '是' : '否'}`;
      } else if (item.device_category === 'serial_board') {
        metric = `数值: ${payload.board_value ?? '--'}`;
        extra = `状态: ${payload.board_status ?? '-'} | 告警: ${payload.alarm ? '是' : '否'}`;
      }
      return `<div class="card">
        <h4>${item.name || '-'}</h4>
        <small>编码: ${item.device_code || '-'} | 分类: ${item.device_category || 'weight'}</small>
        <div style="font-size:30px;margin:8px 0">${metric}</div>
        <div>${statusBadge(rt.status || 'offline')}</div>
        <small>${extra}</small>
        <div><small>更新时间: ${formatTimestamp(rt.timestamp)}</small></div>
        <div class="err"><small>${rt.error || ''}</small></div>
      </div>`;
    });
  container.innerHTML = cards.join('');
}

function renderDashboardMetrics() {
  const box = el('dashboard-metrics');
  const health = state.health || {};
  const metrics = health.metrics || {};
  const bus = metrics.event_bus_stats || {};
  const status = health.status || 'ok';
  box.innerHTML = [
    `健康状态: <b>${status === 'ok' ? '正常' : status === 'degraded' ? '降级' : status}</b>`,
    `运行设备: ${health.online_count || 0}/${health.runtime_count || 0} 在线`,
    `轮询延迟 P95: ${Number(metrics.latency_p95_ms || 0).toFixed(2)} ms`,
    `轮询延迟 P99: ${Number(metrics.latency_p99_ms || 0).toFixed(2)} ms`,
    `轮询错误: ${metrics.poll_errors || 0}`,
    `重连次数: ${metrics.reconnects || 0}`,
    `运行时重启: ${metrics.runtime_restarts || 0}`,
    `事件丢弃: ${bus.dropped || 0}`,
  ].join(' | ');
}

function renderWorkstation(health = state.health || {}) {
  const box = el('dashboard-workstation');
  if (!box) return;
  const code = String(health.workstation_code || '').trim();
  const name = String(health.workstation_name || '').trim();
  if (!code) {
    box.innerHTML = '<strong class="workstation-warning">未配置称量工位代码</strong><span>请在“设置”中完成工位配置。</span>';
    return;
  }
  box.innerHTML = `<span class="workstation-label">当前称量工位</span><strong class="mono">${escapeHTML(code)}</strong>${name ? `<span>${escapeHTML(name)}</span>` : ''}`;
}

async function refreshDashboardMetrics() {
  try {
    state.health = await api('/health');
    renderWorkstation();
    renderDashboardMetrics();
  } catch (e) {
    el('dashboard-metrics').innerHTML = `<span class="err">读取健康指标失败: ${e.message}</span>`;
  }
}

async function refreshWorkstationSettings() {
  try {
    const data = await api('/api/workstation');
    el('workstation-code').value = data.workstation_code || '';
    el('workstation-name').value = data.workstation_name || '';
    el('workstation-result').className = '';
    el('workstation-result').textContent = '';
  } catch (e) {
    el('workstation-result').className = 'err';
    el('workstation-result').textContent = `读取工位配置失败: ${e.message}`;
  }
}

async function saveWorkstation() {
  const code = el('workstation-code').value.trim().toUpperCase();
  const name = el('workstation-name').value.trim();
  const result = el('workstation-result');
  if (!/^[A-Z0-9_-]{1,64}$/.test(code)) {
    result.className = 'err';
    result.textContent = '工位代码必填，且只能包含 A-Z、0-9、_、-，长度为 1-64。';
    return;
  }
  if ([...name].length > 64) {
    result.className = 'err';
    result.textContent = '工位名称不能超过 64 个字符。';
    return;
  }
  try {
    const data = await api('/api/workstation', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ workstation_code: code, workstation_name: name }),
    });
    el('workstation-code').value = data.workstation_code || '';
    el('workstation-name').value = data.workstation_name || '';
    state.health = { ...(state.health || {}), ...data };
    renderWorkstation();
    result.className = 'ok';
    result.textContent = '工位配置已保存。';
  } catch (e) {
    result.className = 'err';
    result.textContent = `保存失败: ${e.message}`;
  }
}

async function refreshDashboardFallback() {
  try {
    const devices = await api('/api/devices');
    state.dashboardStore = {};
    for (const d of devices) state.dashboardStore[d.id] = d;
    renderDashboard();
    await refreshDashboardMetrics();
    el('ws-status').textContent = '实时通道: WebSocket（每 10 秒兜底同步）';
    el('dashboard-error').textContent = '';
  } catch (e) {
    el('dashboard-error').textContent = `加载失败: ${e.message}`;
  }
}

function openDashboardWS() {
  if (state.ws) return;
  const url = `${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}/ws?api_key=${encodeURIComponent(API_KEY)}`;
  const ws = new WebSocket(url);
  state.ws = ws;
  ws.onopen = () => { el('ws-status').textContent = 'WebSocket 已连接'; };
  ws.onclose = () => {
    state.ws = null;
    el('ws-status').textContent = 'WebSocket 重连中...';
    if (state.activeTab === 'dashboard') setTimeout(openDashboardWS, 1000);
  };
  ws.onmessage = ev => {
    const msg = safeParseJSON(ev.data, null);
    if (!msg) return;
    if (msg.type === 'ping') {
      el('ws-status').textContent = 'WebSocket 心跳正常';
      return;
    }
    if (!['weight_update', 'print_event', 'scan_event', 'board_event'].includes(msg.type)) return;
    mergeDashboard(msg);
    renderDashboard();
  };
}

function closeDashboardWS() {
  if (state.ws) {
    state.ws.close();
    state.ws = null;
  }
}

async function refreshDevices() {
  if (state.activeTab !== 'devices') return;
  try {
    const devices = await api('/api/devices');
    state.devices = devices;
    const rows = devices.map(d => {
      const rt = d.runtime || {};
      const displayData = rt.weight != null
        ? formatWeightValue(rt.weight, resolveWeightDecimals(rt))
        : (rt.barcode ?? rt.board_value ?? '-');
      return `<tr>
        <td>${d.id}</td><td>${d.device_code || '-'}</td><td>${d.name}</td><td>${d.device_category || 'weight'}</td>
        <td>${d.protocol_template_id}</td><td>${STATUS_TEXT[rt.status] || rt.status || '离线'}</td>
        <td>${displayData}</td><td>${formatTimestamp(rt.timestamp)}</td><td>${rt.error || '-'}</td>
        <td>${d.enabled ? '是' : '否'}</td>
        <td><button data-edit-device="${d.id}" class="btn-sec">编辑</button> <button data-delete-device="${d.id}">删除</button></td>
      </tr>`;
    }).join('');
    el('devices-table').innerHTML = `<table><thead><tr>
      <th>ID</th><th>编码</th><th>名称</th><th>分类</th><th>模板</th><th>状态</th><th>数据</th><th>时间</th><th>错误</th><th>启用</th><th>操作</th>
    </tr></thead><tbody>${rows}</tbody></table>`;
    el('devices-error').textContent = '';
    refreshDeviceEditOptions();
    el('devices-table').querySelectorAll('button[data-edit-device]').forEach(btn => {
      btn.addEventListener('click', () => openDeviceEditor(btn.dataset.editDevice));
    });
    el('devices-table').querySelectorAll('button[data-delete-device]').forEach(btn => {
      btn.addEventListener('click', () => deleteDevice(btn.dataset.deleteDevice));
    });
  } catch (e) {
    el('devices-error').textContent = `加载失败: ${e.message}`;
  }
}

async function loadProtocolOptions() {
  try {
    state.protocols = await api('/api/protocols');
  } catch {
    state.protocols = [];
  }
  const html = state.protocols.map(p => `<option value="${p.id}">#${p.id} ${p.name} (${p.protocol_type})</option>`).join('');
  el('new-device-protocol').innerHTML = html;
  el('edit-device-protocol').innerHTML = html;
  el('edit-protocol-id').innerHTML = `<option value="">请选择协议</option>${html}`;
  el('step-test-protocol').innerHTML = html;
  if (!el('new-device-protocol').value && state.protocols.length > 0) {
    el('new-device-protocol').value = String(state.protocols[0].id);
  }
  await applyDeviceTemplateDefaults('new');
}

function refreshDeviceEditOptions() {
  const select = el('edit-device-id');
  const prev = String(select.value || '');
  const options = state.devices.map(d => `<option value="${d.id}">#${d.id} [${d.device_code || '-'}] ${d.name || '-'}</option>`).join('');
  select.innerHTML = `<option value="">请选择设备</option>${options}`;
  if (prev && state.devices.some(d => String(d.id) === prev)) {
    select.value = prev;
  }
}

function fillDeviceEditForm(device) {
  el('edit-device-id').value = String(device.id || '');
  el('edit-device-name').value = device.name || '';
  el('edit-device-code').value = device.device_code || '';
  el('edit-device-category').value = device.device_category || 'weight';
  el('edit-device-protocol').value = String(device.protocol_template_id || '');
  el('edit-device-poll').value = Number(device.poll_interval || 1);
  el('edit-device-enabled').value = device.enabled ? 'true' : 'false';
  el('edit-device-conn').value = pretty(device.connection_params || {});
  el('edit-device-vars').value = pretty(device.template_variables || {});
}

async function loadEditDevice() {
  const id = Number(el('edit-device-id').value || 0);
  if (!id) return;
  try {
    const d = await api(`/api/devices/${id}`);
    fillDeviceEditForm(d);
    el('update-device-result').textContent = '';
  } catch (e) {
    el('update-device-result').className = 'err';
    el('update-device-result').textContent = `加载设备失败: ${e.message}`;
  }
}

async function openDeviceEditor(id) {
  el('edit-device-id').value = String(id || '');
  await loadEditDevice();
}

async function updateDevice() {
  const id = Number(el('edit-device-id').value || 0);
  if (!id) {
    el('update-device-result').className = 'err';
    el('update-device-result').textContent = '请先选择设备';
    return;
  }
  const payload = {
    device_code: el('edit-device-code').value,
    device_category: el('edit-device-category').value,
    name: el('edit-device-name').value,
    protocol_template_id: Number(el('edit-device-protocol').value),
    connection_params: safeParseJSON(el('edit-device-conn').value, {}),
    template_variables: safeParseJSON(el('edit-device-vars').value, {}),
    poll_interval: Number(el('edit-device-poll').value || 1),
    enabled: el('edit-device-enabled').value === 'true',
  };
  try {
    const updated = await api(`/api/devices/${id}`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    el('update-device-result').className = 'ok';
    el('update-device-result').textContent = `保存成功：设备ID=${updated.id}`;
    await refreshDevices();
    await refreshControlDevices();
    await refreshDebugDevices();
    await loadEditDevice();
  } catch (e) {
    el('update-device-result').className = 'err';
    el('update-device-result').textContent = `保存失败: ${e.message}`;
  }
}

async function testDeviceConnection() {
  try {
    const protocolTemplateID = Number(el('edit-device-protocol').value || 0);
    if (!protocolTemplateID) {
      throw new Error('请先选择协议模板');
    }
    const connectionParams = parseJSONOrThrow(el('edit-device-conn').value, '连接参数');
    const result = await api('/api/devices/test-connection', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        protocol_template_id: protocolTemplateID,
        connection_params: connectionParams,
        timeout_ms: 1500,
      }),
    });
    el('test-device-connection-result').className = 'ok';
    el('test-device-connection-result').textContent =
      `连接成功：${result.endpoint}（耗时 ${Number(result.elapsed_ms || 0).toFixed(2)} ms）`;
  } catch (e) {
    el('test-device-connection-result').className = 'err';
    el('test-device-connection-result').textContent = `连接失败: ${e.message}`;
  }
}

async function createDevice() {
  const payload = {
    device_code: el('new-device-code').value,
    device_category: el('new-device-category').value,
    name: el('new-device-name').value,
    protocol_template_id: Number(el('new-device-protocol').value),
    connection_params: safeParseJSON(el('new-device-conn').value, {}),
    template_variables: safeParseJSON(el('new-device-vars').value, {}),
    poll_interval: Number(el('new-device-poll').value || 1),
    enabled: el('new-device-enabled').value === 'true',
  };
  try {
    const created = await api('/api/devices', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) });
    el('create-device-result').className = 'ok';
    el('create-device-result').textContent = `创建成功：设备ID=${created.id}，编码=${created.device_code}`;
    await refreshDevices();
    await refreshControlDevices();
    await refreshDebugDevices();
  } catch (e) {
    el('create-device-result').className = 'err';
    el('create-device-result').textContent = `创建失败: ${e.message}`;
  }
}

async function deleteDevice(id) {
  if (!confirm(`确认删除设备 ${id} 吗？`)) return;
  try {
    await api(`/api/devices/${id}`, { method: 'DELETE' });
    await refreshDevices();
    await refreshControlDevices();
    await refreshDebugDevices();
  } catch (e) {
    el('devices-error').textContent = `删除失败: ${e.message}`;
  }
}

function extractManualSteps(template) {
  const steps = Array.isArray(template?.steps) ? template.steps : [];
  return steps.filter(s => (s.trigger || 'poll') === 'manual' && s.id).map(s => ({ id: s.id, name: s.name || s.id, action: s.action || '' }));
}

function findQuickStepId(manualSteps, command) {
  const exactId = command === 'tare_clear' ? ['tare_clear', 'clear_tare'] : [command];
  for (const step of manualSteps) {
    const id = String(step.id || '').toLowerCase();
    if (exactId.includes(id)) return step.id;
  }
  const keywords = command === 'tare'
    ? ['tare', '去皮']
    : command === 'tare_clear'
      ? ['tare_clear', 'tac', 'clear tare', 'tare clear', '清皮', '清除皮重']
      : command === 'zero'
        ? ['zero', '清零', '置零', '归零']
        : [];
  for (const step of manualSteps) {
    const text = `${step.id} ${step.name} ${step.action}`.toLowerCase();
    if (command === 'tare' && /tare[_\-\s]?clear|clear[_\-\s]?tare|tac/.test(text)) continue;
    if (keywords.some(k => text.includes(k))) return step.id;
  }
  return null;
}

async function refreshControlDevices() {
  if (state.activeTab !== 'control') return;
  try {
    const deviceSelect = el('control-device');
    const stepSelect = el('control-step');
    const previousDeviceId = Number(deviceSelect.value || 0);
    const previousStepId = String(stepSelect.value || '');
    const devices = await api('/api/devices');
    const enabled = devices.filter(d => d.enabled);
    deviceSelect.innerHTML = enabled.map(d => `<option value="${d.id}">#${d.id} [${d.device_code || '-'}] ${d.name}</option>`).join('');
    if (!enabled.length) {
      stepSelect.innerHTML = '';
      return;
    }
    if (previousDeviceId && enabled.some(d => Number(d.id) === previousDeviceId)) {
      deviceSelect.value = String(previousDeviceId);
    }
    const currentDeviceId = Number(deviceSelect.value || 0);
    const preferredStepId = currentDeviceId === previousDeviceId ? previousStepId : '';
    await loadControlSteps({ preferredStepId });
  } catch (e) {
    el('control-result').className = 'err';
    el('control-result').textContent = `加载设备失败: ${e.message}`;
  }
}

async function loadControlSteps(options = {}) {
  const preferredStepId = typeof options.preferredStepId === 'string' ? options.preferredStepId : String(el('control-step').value || '');
  const deviceId = Number(el('control-device').value || 0);
  if (!deviceId) {
    el('control-step').innerHTML = '';
    return;
  }
  try {
    const device = await api(`/api/devices/${deviceId}`);
    const protocol = await api(`/api/protocols/${device.protocol_template_id}`);
    state.controlManualSteps = extractManualSteps(protocol.template || {});
    const stepSelect = el('control-step');
    stepSelect.innerHTML = state.controlManualSteps.map(s => `<option value="${s.id}">${s.name} (${s.id}) [${s.action}]</option>`).join('');
    if (preferredStepId && state.controlManualSteps.some(s => s.id === preferredStepId)) {
      stepSelect.value = preferredStepId;
    }
  } catch (e) {
    el('control-result').className = 'err';
    el('control-result').textContent = `加载步骤失败: ${e.message}`;
  }
}

async function runControl(mode) {
  const deviceId = Number(el('control-device').value || 0);
  if (!deviceId) return;
  let stepId = el('control-step').value;
  if (mode === 'tare') stepId = findQuickStepId(state.controlManualSteps, 'tare');
  if (mode === 'tare_clear') stepId = findQuickStepId(state.controlManualSteps, 'tare_clear');
  if (mode === 'zero') stepId = findQuickStepId(state.controlManualSteps, 'zero');
  if (!stepId) {
    el('control-result').className = 'err';
    el('control-result').textContent = '未找到匹配的手动步骤';
    return;
  }
  const params = safeParseJSON(el('control-params').value, {});
  try {
    const result = await api(`/api/devices/${deviceId}/execute`, {
      method: 'POST', headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ step_id: stepId, params }),
    });
    el('control-result').className = 'ok';
    const modeText = mode === 'tare' ? '去皮' : mode === 'tare_clear' ? '清皮' : mode === 'zero' ? '清零' : '手动';
    el('control-result').textContent = `执行成功：${modeText}（${stepId}）`;
    el('control-detail').textContent = pretty(withDecodedRawPayload(result));
  } catch (e) {
    el('control-result').className = 'err';
    el('control-result').textContent = `执行失败: ${e.message}`;
  }
}

async function refreshDebugDevices() {
  if (state.activeTab !== 'device-debug') return;
  try {
    const devices = await api('/api/devices');
    const filtered = devices.filter(d => ['printer_tsc', 'scanner', 'serial_board'].includes(d.device_category || 'weight'));
    el('debug-device').innerHTML = filtered.map(d => `<option value="${d.id}">#${d.id} ${d.name} [${d.device_category}]</option>`).join('');
    await refreshDebugRuntime();
  } catch (e) {
    el('debug-result').className = 'err';
    el('debug-result').textContent = `加载失败: ${e.message}`;
  }
}

async function refreshDebugRuntime() {
  if (state.activeTab !== 'device-debug') return;
  const deviceId = Number(el('debug-device').value || 0);
  if (!deviceId) return;
  try {
    const device = await api(`/api/devices/${deviceId}`);
    el('debug-runtime').textContent = pretty({
      device_id: device.id,
      device_code: device.device_code,
      device_category: device.device_category,
      runtime: device.runtime,
    });
    const category = device.device_category || 'weight';
    if (category === 'printer_tsc') {
      el('debug-action').innerHTML = '<option value="print">打印</option>';
    } else if (category === 'scanner') {
      el('debug-action').innerHTML = '<option value="scanner_last">扫码结果</option>';
    } else if (category === 'serial_board') {
      el('debug-action').innerHTML = '<option value="board_status">看板状态</option>';
    }
  } catch (e) {
    el('debug-runtime').textContent = pretty({ 错误: e.message });
  }
}

async function runDebugAction() {
  const deviceId = Number(el('debug-device').value || 0);
  if (!deviceId) return;
  const action = el('debug-action').value;
  const params = safeParseJSON(el('debug-params').value, {});
  try {
    let result;
    if (action === 'print') {
      result = await api(`/api/printers/${deviceId}/print`, {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ params }),
      });
    } else if (action === 'scanner_last') {
      result = await api(`/api/scanners/${deviceId}/last`);
    } else if (action === 'board_status') {
      result = await api(`/api/boards/${deviceId}/status`);
    }
    el('debug-result').className = 'ok';
    const actionText = action === 'print' ? '打印' : action === 'scanner_last' ? '扫码结果' : '看板状态';
    el('debug-result').textContent = `执行成功：${actionText}`;
    el('debug-action-result').textContent = pretty(result);
    await refreshDebugRuntime();
  } catch (e) {
    el('debug-result').className = 'err';
    el('debug-result').textContent = `执行失败: ${e.message}`;
  }
}

async function refreshProtocols() {
  if (state.activeTab !== 'protocols') return;
  try {
    const protocols = await api('/api/protocols');
    const devices = await api('/api/devices');
    state.protocols = protocols;
    const usage = {};
    for (const d of devices) usage[d.protocol_template_id] = (usage[d.protocol_template_id] || 0) + 1;
    const rows = protocols.map(p => `<tr><td>${p.id}</td><td>${p.name}</td><td>${protocolTypeText(p.protocol_type)}</td><td>${protocolDescText(p.description)}</td><td>${usage[p.id] || 0}</td><td>${p.is_system ? '是' : '否'}</td></tr>`).join('');
    el('protocols-list').innerHTML = `<table><thead><tr><th>ID</th><th>名称</th><th>类型</th><th>描述</th><th>绑定数</th><th>系统模板</th></tr></thead><tbody>${rows}</tbody></table>`;
    const options = protocols.map(p => `<option value="${p.id}">#${p.id} ${p.name} (${p.protocol_type})</option>`).join('');
    el('edit-protocol-id').innerHTML = `<option value="">请选择协议</option>${options}`;
    el('step-test-protocol').innerHTML = options;
    el('protocols-error').textContent = '';
  } catch (e) {
    el('protocols-error').textContent = `加载失败: ${e.message}`;
  }
}

function markPrintAgentDirty() {
  state.printAgent.dirty = true;
}

async function refreshPrintAgentCandidates(selectedValue = '') {
  try {
    const result = await api('/api/print-agent/bartender-candidates');
    const items = Array.isArray(result.items) ? result.items : [];
    state.printAgent.candidates = items;
    const select = el('print-agent-bartender-exe');
    const options = ['<option value="">自动探测</option>']
      .concat(items.map(item => `<option value="${escapeHTML(item)}">${escapeHTML(item)}</option>`));
    if (selectedValue && !items.includes(selectedValue)) {
      options.push(`<option value="${escapeHTML(selectedValue)}">${escapeHTML(selectedValue)} (当前配置)</option>`);
    }
    select.innerHTML = options.join('');
    select.value = selectedValue || '';
  } catch (e) {
    el('print-agent-error').textContent = `加载 BarTender 可执行文件候选失败: ${e.message}`;
  }
}

function updateTemplateMappingFromInputs() {
  const templateCode = el('print-agent-template-code').value.trim();
  const templatePath = el('print-agent-template-path').value.trim();
  if (!templateCode) throw new Error('模板编码不能为空');
  if (!templatePath) throw new Error('模板文件不能为空');
  const mappings = safeParseJSON(el('print-agent-template-mappings').value, {});
  mappings[templateCode] = templatePath;
  el('print-agent-template-mappings').value = pretty(mappings);
  markPrintAgentDirty();
}

function renderPrintAgentStatus(status) {
  if (!status || typeof status !== 'object') {
    el('print-agent-status').innerHTML = '暂无状态';
    return;
  }
  const health = !status.enabled
    ? '未启用'
    : status.running
      ? (Number(status.consecutive_failures || 0) > 0 ? `运行中，连续失败 ${Number(status.consecutive_failures || 0)} 次` : '运行正常')
      : '未运行';
  const cards = [
    ['总体状态', health],
    ['启用状态', status.enabled ? '是' : '否'],
    ['运行状态', status.running ? '运行中' : '未运行'],
    ['当前阶段', status.current_stage_text || '-'],
    ['客户端 ID', status.client_id || '-'],
    ['服务端地址', status.server_url || '-'],
    ['代理启动时间', formatTimestamp(status.agent_started_at)],
    ['当前任务', status.current_job_code || '-'],
    ['活动任务数', Number(status.active_jobs || 0)],
    ['工作并发数', Number(status.worker_count || 0)],
    ['成功次数', Number(status.success_count || 0)],
    ['失败次数', Number(status.failed_count || 0)],
    ['跳过次数', Number(status.skipped_count || 0)],
    ['最近轮询', formatTimestamp(status.last_poll_at)],
    ['轮询耗时', formatDurationMS(status.last_poll_duration_ms)],
    ['轮询结果', status.last_poll_message || '-'],
    ['最近认领', formatTimestamp(status.last_claim_at)],
    ['最近成功', formatTimestamp(status.last_success_at)],
    ['打印耗时', formatDurationMS(status.last_print_duration_ms)],
    ['回传耗时', formatDurationMS(status.last_report_duration_ms)],
    ['最近错误', status.last_error || '-'],
  ];
  el('print-agent-status').innerHTML = `<div class="status-grid">
    ${cards.map(([label, value]) => `<div class="status-item">
      <span class="label">${escapeHTML(label)}</span>
      <span class="value">${escapeHTML(String(value))}</span>
    </div>`).join('')}
  </div>`;
}

let eventWidths;
let pendingEvents = null;
function renderPrintAgentEvents(items) {
  const host = el('print-agent-events');
  const previous = host.querySelector('.event-table-wrap');
  // Keep the visible history stable even when new entries push old rows out of the limit.
  if (previous?.scrollTop > 0) {
    pendingEvents = items || [];
    return;
  }
  pendingEvents = null;
  const rows = (Array.isArray(items) ? items : []).slice(0, 30);
  if (!rows.length) {
    el('print-agent-events').innerHTML = '<div class="diag">暂无任务流水</div>';
    return;
  }
  const html = rows.map(item => {
      const status = item.status || '';
      const title = [
        item.message || '',
        item.recommendation ? `处理建议：${item.recommendation}` : '',
        item.template_code ? `模板：${item.template_code}` : '',
        item.printer_name ? `打印机：${item.printer_name}` : '',
      ].filter(Boolean).join('\n');
      return `<tr class="event-row ${escapeHTML(status)}" title="${escapeHTML(title)}">
        <td>${escapeHTML(formatTimestamp(item.time))}</td>
        <td><span class="event-pill">${escapeHTML(item.stage_text || item.stage || '处理中')}</span></td>
        <td class="mono event-code">${escapeHTML(item.job_code || item.job_id || '-')}</td>
        <td>${escapeHTML(item.mode_text || '-')}</td>
        <td>${escapeHTML(formatDurationMS(item.duration_ms))}</td>
        <td class="event-message">${escapeHTML(item.message || '-')}</td>
      </tr>`;
    }).join('');
  if (previous) {
    previous.querySelector('tbody').innerHTML = html;
    return;
  }
  host.innerHTML = `<div class="event-table-wrap"><table class="event-table"><thead><tr>
    <th>时间</th><th>阶段</th><th>任务</th><th>模式</th><th>耗时</th><th>说明</th>
  </tr></thead><tbody>${html}</tbody></table></div>`;
  const table = host.querySelector('table');
  const headers = Array.from(table.tHead.rows[0].cells);
  function applyWidths() {
    table.style.width = eventWidths.reduce((a, b) => a + b, 0) + 'px';
    headers.forEach((th, i) => th.style.width = eventWidths[i] + 'px');
  }
  if (eventWidths) applyWidths();
  table.parentElement.addEventListener('scroll', () => {
    if (table.parentElement.scrollTop === 0 && pendingEvents) renderPrintAgentEvents(pendingEvents);
  });
  headers.forEach((th, i) => {
    const grip = document.createElement('span');
    grip.className = 'event-grip';
    grip.title = '拖动调整列宽';
    th.appendChild(grip);
    grip.onpointerdown = e => {
      if (e.button !== 0) return;
      e.preventDefault();
      eventWidths = headers.map(cell => cell.offsetWidth);
      const start = eventWidths[i];
      grip.setPointerCapture(e.pointerId);
      grip.onpointermove = move => {
        if (move.pointerId !== e.pointerId) return;
        eventWidths[i] = Math.max(56, start + move.clientX - e.clientX);
        applyWidths();
      };
      grip.onlostpointercapture = () => { grip.onpointermove = null; };
    };
  });
}

function renderPrintAgentJobs(items) {
  const rows = Array.isArray(items) ? items : [];
  if (!rows.length) {
    el('print-agent-jobs').innerHTML = '<div class="diag">暂无任务记录</div>';
    return;
  }
  el('print-agent-jobs').innerHTML = `<table><thead><tr>
    <th>时间</th><th>任务编号</th><th>模板编码</th><th>打印机</th><th>状态</th><th>说明</th>
  </tr></thead><tbody>
    ${rows.map(item => `<tr>
      <td>${escapeHTML(formatTimestamp(item.time))}</td>
      <td>${escapeHTML(item.job_code || item.job_id || '-')}</td>
      <td>${escapeHTML(item.template_code || '-')}</td>
      <td>${escapeHTML(item.printer_name || '-')}</td>
      <td>${escapeHTML(item.status === 'success' ? '已提交' : item.status === 'sync_pending' ? '待同步' : item.status === 'failed' ? '失败' : item.status === 'skipped' ? '已跳过' : item.status || '-')}</td>
      <td>${escapeHTML(item.message || '-')}</td>
    </tr>`).join('')}
  </tbody></table>`;
}

async function refreshPrintAgent(force = false) {
  try {
    const [config, status, jobs, events] = await Promise.all([
      force || !state.printAgent.config ? api('/api/print-agent/config') : state.printAgent.config,
      api('/api/print-agent/status'),
      api('/api/print-agent/jobs'),
      api('/api/print-agent/events'),
    ]);
    state.printAgent.config = config;
    state.printAgent.status = status;
    state.printAgent.jobs = jobs.items || [];
    state.printAgent.events = events.items || [];

    if (force && !state.printAgent.dirty) {
      el('print-agent-enabled').value = config.enabled ? 'true' : 'false';
      el('print-agent-server-url').value = config.server_url || '';
      el('print-agent-api-key').value = config.agent_api_key || '';
      el('print-agent-client-id').value = config.client_id || '';
      el('print-agent-job-type').value = config.job_type || 'bartender';
      el('print-agent-poll-interval').value = Number(config.poll_interval_ms || 2000);
      el('print-agent-skip-before-startup').value = config.skip_jobs_before_startup === false ? 'false' : 'true';
      el('print-agent-max-job-age').value = Number(config.max_job_age_minutes ?? 30);
      el('print-agent-missing-created-at-policy').value = config.missing_created_at_policy === 'skip' ? 'skip' : 'print';
      el('print-agent-default-printer').value = config.default_printer_name || '';
      el('print-agent-template-mappings').value = pretty(config.template_mappings || {});
      await refreshPrintAgentCandidates(config.bartender_executable || '');
      state.printAgent.dirty = false;
    }
    el('print-agent-error').textContent = '';
    renderPrintAgentStatus(status);
    renderPrintAgentEvents(state.printAgent.events);
    renderPrintAgentJobs(state.printAgent.jobs);
  } catch (e) {
    el('print-agent-error').textContent = `加载云打印状态失败: ${e.message}`;
  }
}

async function savePrintAgentConfig() {
  try {
    const payload = {
      enabled: el('print-agent-enabled').value === 'true',
      server_url: el('print-agent-server-url').value.trim(),
      agent_api_key: el('print-agent-api-key').value.trim(),
      client_id: el('print-agent-client-id').value.trim(),
      job_type: el('print-agent-job-type').value.trim() || 'bartender',
      poll_interval_ms: Number(el('print-agent-poll-interval').value || 2000),
      skip_jobs_before_startup: el('print-agent-skip-before-startup').value === 'true',
      max_job_age_minutes: Number(el('print-agent-max-job-age').value || 0),
      missing_created_at_policy: el('print-agent-missing-created-at-policy').value === 'skip' ? 'skip' : 'print',
      default_printer_name: el('print-agent-default-printer').value.trim(),
      bartender_executable: el('print-agent-bartender-exe').value.trim(),
      template_mappings: parseJSONOrThrow(el('print-agent-template-mappings').value, '模板映射'),
    };
    await api('/api/print-agent/config', {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    el('print-agent-save-result').className = 'ok';
    el('print-agent-save-result').textContent = '保存成功';
    state.printAgent.dirty = false;
    await refreshPrintAgent(true);
  } catch (e) {
    el('print-agent-save-result').className = 'err';
    el('print-agent-save-result').textContent = `保存失败: ${e.message}`;
  }
}

async function triggerPrintAgentPollOnce() {
  try {
    await api('/api/print-agent/poll-once', { method: 'POST' });
    el('print-agent-save-result').className = 'ok';
    el('print-agent-save-result').textContent = '已触发一次轮询';
    await refreshPrintAgent(true);
  } catch (e) {
    el('print-agent-save-result').className = 'err';
    el('print-agent-save-result').textContent = `触发失败: ${e.message}`;
  }
}

async function browseBarTenderExecutable() {
  try {
    const selected = await pickLocalFile('选择 BarTender 可执行文件', 'Executable files (*.exe)|*.exe|All files (*.*)|*.*');
    if (!selected) return;
    await refreshPrintAgentCandidates(selected);
    el('print-agent-bartender-exe').value = selected;
    markPrintAgentDirty();
    el('print-agent-save-result').className = 'ok';
    el('print-agent-save-result').textContent = '已选择 BarTender 可执行文件';
  } catch (e) {
    el('print-agent-save-result').className = 'err';
    el('print-agent-save-result').textContent = `选择失败: ${e.message}`;
  }
}

async function browseTemplateFile() {
  try {
    const selected = await pickLocalFile('选择 BarTender 标签模板', 'BarTender template (*.btw)|*.btw|All files (*.*)|*.*');
    if (!selected) return;
    el('print-agent-template-path').value = selected;
    const templateCodeNode = el('print-agent-template-code');
    if (!templateCodeNode.value.trim()) {
      const fileName = selected.split(/[\\/]/).pop() || '';
      const derivedCode = fileName
        .replace(/\.btw$/i, '')
        .replace(/[^a-zA-Z0-9]+/g, '_')
        .replace(/^_+|_+$/g, '')
        .toLowerCase();
      if (derivedCode) templateCodeNode.value = derivedCode;
    }
    markPrintAgentDirty();
    el('print-agent-save-result').className = 'ok';
    el('print-agent-save-result').textContent = '已选择模板文件，可点击“加入映射”';
  } catch (e) {
    el('print-agent-save-result').className = 'err';
    el('print-agent-save-result').textContent = `选择失败: ${e.message}`;
  }
}

function applyTemplateMapping() {
  try {
    updateTemplateMappingFromInputs();
    el('print-agent-save-result').className = 'ok';
    el('print-agent-save-result').textContent = '模板映射已写入 JSON，记得点击保存配置';
  } catch (e) {
    el('print-agent-save-result').className = 'err';
    el('print-agent-save-result').textContent = `加入映射失败: ${e.message}`;
  }
}

function fillRemotePrintExample(count = 10) {
  if (!el('remote-print-template-code').value.trim()) {
    el('remote-print-template-code').value = el('print-agent-template-code').value.trim() || 'material_label_v1';
  }
  const label = {
    品名: '测试物料',
    规格: '1kg/袋',
    批号: 'TEST-001',
    净重: '1.000kg',
    皮重: '',
    毛重: '',
    存放人: '打印测试',
    存放时间: '',
    储存条件: '',
    barcode: 'TEST-001',
  };
  const batch = el('remote-print-mode').value === 'bartender_batch_v1';
  el('remote-print-payload').value = pretty(batch ? {
    labels: Array.from({ length: count }, (_, i) => {
      const number = String(i + 1).padStart(3, '0');
      return {
        sequence: i + 1,
        named_data: { ...label, 品名: `测试物料 ${number}`, barcode: `TEST-${number}` },
      };
    }),
  } : label);
  el('remote-print-result').textContent = '';
  el('remote-print-response').textContent = '暂无直连测试结果';
  renderRemotePrintGuide();
}

function remotePrintPayloadFromInputs({ strict = false } = {}) {
  return {
    job_code: el('remote-print-job-code').value.trim(),
    job_type: el('remote-print-mode').value,
    template_code: el('remote-print-template-code').value.trim(),
    printer_name: el('remote-print-printer-name').value.trim(),
    copies: Number(el('remote-print-copies').value || 1),
    payload: strict
      ? parseJSONOrThrow(el('remote-print-payload').value, '直连测试 Payload')
      : safeParseJSON(el('remote-print-payload').value, {}),
  };
}

function buildRemotePrintRequestExample() {
  const body = pretty(remotePrintPayloadFromInputs());
  return [
    'POST /api/remote-print/jobs HTTP/1.1',
    `Host: ${location.host}`,
    'X-API-Key: <本机授权密钥>',
    'Content-Type: application/json',
    '',
    body,
  ].join('\n');
}

function renderRemotePrintGuide() {
  const endpoint = `${BASE}/api/remote-print/jobs`;
  el('remote-print-endpoint').value = endpoint;
  el('remote-print-api-key').value = '已隐藏';
  el('remote-print-request-example').textContent = buildRemotePrintRequestExample();
}

async function copyTextToClipboard(text) {
  if (navigator.clipboard?.writeText) {
    await navigator.clipboard.writeText(text);
    return;
  }
  const area = document.createElement('textarea');
  area.value = text;
  area.style.position = 'fixed';
  area.style.opacity = '0';
  document.body.appendChild(area);
  area.focus();
  area.select();
  document.execCommand('copy');
  area.remove();
}

async function copyRemotePrintURL() {
  await copyTextToClipboard(el('remote-print-endpoint').value);
  el('remote-print-result').className = 'ok';
  el('remote-print-result').textContent = '请求地址已复制';
}

async function copyRemotePrintExample() {
  await copyTextToClipboard(el('remote-print-request-example').textContent);
  el('remote-print-result').className = 'ok';
  el('remote-print-result').textContent = '请求示例已复制';
}

async function submitRemotePrintJob() {
  const button = el('remote-print-submit');
  const resultNode = el('remote-print-result');
  button.disabled = true;
  resultNode.className = '';
  resultNode.textContent = '正在提交打印…';
  el('remote-print-response').textContent = '等待打印结果';
  try {
    const payload = remotePrintPayloadFromInputs({ strict: true });
    const result = await api('/api/remote-print/jobs', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
    });
    const labelCount = result.job?.result?.label_count || 1;
    const copies = result.job?.result?.copies || 1;
    const durationMS = result.job?.result?.bartender_duration_ms;
    const duration = Number.isFinite(durationMS) ? ` · BarTender 用时 ${(durationMS / 1000).toFixed(2)} 秒` : '';
    resultNode.className = result.ok ? 'ok' : 'err';
    resultNode.textContent = result.ok
      ? `已提交 ${labelCount} 条标签，每条 ${copies} 份${duration}`
      : (result.message || '打印结果未确认，请核对出纸');
    el('remote-print-response').textContent = pretty(result);
    await refreshPrintAgent(true);
  } catch (e) {
    resultNode.className = 'err';
    resultNode.textContent = `提交失败：${e.message}`;
    el('remote-print-response').textContent = '暂无直连测试结果';
  } finally {
    button.disabled = false;
  }
}

async function createProtocol() {
  try {
    const payload = { ...getProtocolPayload('new'), is_system: false };
    const created = await api('/api/protocols', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) });
    el('create-protocol-result').className = 'ok';
    el('create-protocol-result').textContent = `创建成功：协议ID=${created.id}`;
    await refreshProtocols();
    await loadProtocolOptions();
  } catch (e) {
    el('create-protocol-result').className = 'err';
    el('create-protocol-result').textContent = `创建失败: ${e.message}`;
  }
}

async function loadEditProtocol() {
  const id = Number(el('edit-protocol-id').value || 0);
  if (!id) {
    setProtocolEditorText('edit', '{}');
    state.protocolEditors.edit.highlightLine = null;
    state.protocolEditors.edit.lineCount = 0;
    renderProtocolEditorVisual('edit', null);
    el('edit-protocol-template-status').className = 'editor-status';
    el('edit-protocol-template-status').textContent = 'JSON 诊断：请选择协议';
    el('edit-protocol-template-errors').innerHTML = '';
    el('update-protocol-btn').disabled = true;
    return;
  }
  try {
    const p = await api(`/api/protocols/${id}`);
    el('edit-protocol-name').value = p.name || '';
    el('edit-protocol-desc').value = p.description || '';
    el('edit-protocol-type').value = p.protocol_type || '';
    const editorTemplate = {
      ...(p.template || {}),
      name: p.name || '',
      description: p.description || '',
      protocol_type: p.protocol_type || '',
    };
    setProtocolEditorText('edit', pretty(editorTemplate));
    onProtocolTemplateInput('edit');
  } catch (e) {
    el('edit-protocol-result').className = 'err';
    el('edit-protocol-result').textContent = e.message;
  }
}

async function updateProtocol() {
  const id = Number(el('edit-protocol-id').value || 0);
  if (!id) return;
  try {
    const payload = getProtocolPayload('edit');
    const updated = await api(`/api/protocols/${id}`, { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) });
    el('edit-protocol-result').className = 'ok';
    el('edit-protocol-result').textContent = `更新成功：协议ID=${updated.id}`;
    await refreshProtocols();
    await loadProtocolOptions();
  } catch (e) {
    el('edit-protocol-result').className = 'err';
    el('edit-protocol-result').textContent = `更新失败: ${e.message}`;
  }
}

async function deleteProtocol() {
  const id = Number(el('edit-protocol-id').value || 0);
  if (!id) return;
  if (!confirm(`确认删除协议 ${id} 吗？`)) return;
  try {
    await api(`/api/protocols/${id}`, { method: 'DELETE' });
    el('edit-protocol-result').className = 'ok';
    el('edit-protocol-result').textContent = `删除成功：协议ID=${id}`;
    await refreshProtocols();
    await loadProtocolOptions();
  } catch (e) {
    el('edit-protocol-result').className = 'err';
    el('edit-protocol-result').textContent = `删除失败: ${e.message}`;
  }
}

async function runStepTest() {
  const protocolId = Number(el('step-test-protocol').value || 0);
  if (!protocolId) return;
  const payload = {
    connection_params: safeParseJSON(el('step-test-conn').value, {}),
    template_variables: safeParseJSON(el('step-test-vars').value, {}),
    step_id: el('step-test-id').value,
    step_context: el('step-test-context').value,
    allow_write: el('step-test-allow-write').checked,
    test_payload: el('step-test-payload').value,
    previous_steps: {},
  };
  try {
    const result = await api(`/api/protocols/${protocolId}/test-step`, {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload),
    });
    el('step-test-result').textContent = pretty(result);
  } catch (e) {
    el('step-test-result').textContent = pretty({ 错误: e.message });
  }
}

async function refreshSerialPorts() {
  try {
    const result = await api('/api/serial-debug/ports');
    const ports = result.ports || [];
    el('serial-port').innerHTML = ports.map(p => `<option value="${p.device}">${p.device} - ${p.description || p.name || ''}</option>`).join('');
  } catch (e) {
    el('serial-status').innerHTML = `<span class="err">端口扫描失败: ${e.message}</span>`;
  }
}

async function serialOpen() {
  const payload = {
    port: el('serial-port').value,
    baudrate: Number(el('serial-baud').value || 9600),
    bytesize: Number(el('serial-bytesize').value || 8),
    parity: el('serial-parity').value,
    stopbits: Number(el('serial-stopbits').value || 1),
    timeout_ms: Number(el('serial-timeout').value || 300),
  };
  try {
    const result = await api('/api/serial-debug/open', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) });
    el('serial-status').innerHTML = `<span class="ok">已连接: ${result.settings?.port || payload.port}</span>`;
  } catch (e) {
    el('serial-status').innerHTML = `<span class="err">打开失败: ${e.message}</span>`;
  }
}

async function serialClose() {
  try {
    await api('/api/serial-debug/close', { method: 'POST' });
    el('serial-status').innerHTML = '<span>已断开</span>';
  } catch (e) {
    el('serial-status').innerHTML = `<span class="err">关闭失败: ${e.message}</span>`;
  }
}

async function serialSend() {
  const payload = {
    data: el('serial-send-data').value,
    data_format: el('serial-data-format').value,
    encoding: el('serial-encoding').value,
    line_ending: el('serial-line-ending').value,
  };
  try {
    const result = await api('/api/serial-debug/send', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) });
    el('serial-send-result').className = 'ok';
    el('serial-send-result').textContent = `发送成功：${result.bytes_sent} 字节`;
  } catch (e) {
    el('serial-send-result').className = 'err';
    el('serial-send-result').textContent = `发送失败: ${e.message}`;
  }
}

async function refreshSerialRuntime() {
  if (state.activeTab !== 'serial-debug') return;
  try {
    const status = await api('/api/serial-debug/status');
    el('serial-status').innerHTML = `<span class="${status.connected ? 'ok' : ''}">${status.connected ? '已连接' : '未连接'}</span> ${status.last_error ? `<span class="err">${status.last_error}</span>` : ''}`;
    if (status.connected) {
      try { await api('/api/serial-debug/read?max_bytes=2048&timeout_ms=30&encoding=utf-8'); } catch {}
    }
    const logs = await api(`/api/serial-debug/logs?last_seq=${state.serialSeq}&limit=400`);
    state.serialSeq = logs.next_seq || state.serialSeq;
    for (const entry of (logs.entries || [])) {
      state.serialLogs.push(`[${formatTimestamp(entry.timestamp)}] ${entry.direction} ${entry.bytes}B: ${entry.text || ''} | 十六进制: ${entry.hex || ''}`);
    }
    if (state.serialLogs.length > 300) state.serialLogs = state.serialLogs.slice(-300);
    el('serial-log').textContent = state.serialLogs.length ? state.serialLogs.join('\n') : '暂无日志';
  } catch (e) {
    el('serial-status').innerHTML = `<span class="err">串口状态刷新失败: ${e.message}</span>`;
  }
}

function clearSerialLogs() {
  state.serialLogs = [];
  el('serial-log').textContent = '暂无日志';
}

function refreshCurrentTab() {
  if (state.activeTab === 'dashboard') refreshDashboardFallback();
  if (state.activeTab === 'devices') refreshDevices();
  if (state.activeTab === 'control') refreshControlDevices();
  if (state.activeTab === 'device-debug') refreshDebugDevices();
  if (state.activeTab === 'protocols') refreshProtocols();
  if (state.activeTab === 'print-agent') refreshPrintAgent(false);
  if (state.activeTab === 'serial-debug') refreshSerialRuntime();
  if (state.activeTab === 'settings') refreshWorkstationSettings();
}

function bindEvents() {
  el('create-device-btn').addEventListener('click', createDevice);
  el('new-device-protocol').addEventListener('change', () => applyDeviceTemplateDefaults('new'));
  el('edit-device-id').addEventListener('change', loadEditDevice);
  el('edit-device-protocol').addEventListener('change', () => applyDeviceTemplateDefaults('edit'));
  el('update-device-btn').addEventListener('click', updateDevice);
  el('test-device-connection-btn').addEventListener('click', testDeviceConnection);
  el('control-device').addEventListener('change', () => loadControlSteps({ preferredStepId: '' }));
  el('control-tare').addEventListener('click', () => runControl('tare'));
  el('control-clear-tare').addEventListener('click', () => runControl('tare_clear'));
  el('control-zero').addEventListener('click', () => runControl('zero'));
  el('control-run').addEventListener('click', () => runControl('custom'));
  el('debug-device').addEventListener('change', refreshDebugRuntime);
  el('debug-run').addEventListener('click', runDebugAction);

  el('create-protocol-btn').addEventListener('click', createProtocol);
  el('new-protocol-template').addEventListener('input', () => onProtocolTemplateInput('new'));
  el('edit-protocol-template').addEventListener('input', () => onProtocolTemplateInput('edit'));
  el('new-protocol-template').addEventListener('scroll', () => renderProtocolEditorVisual('new', state.protocolEditors.new.highlightLine));
  el('edit-protocol-template').addEventListener('scroll', () => renderProtocolEditorVisual('edit', state.protocolEditors.edit.highlightLine));
  el('new-protocol-template-gutter').addEventListener('click', e => {
    const line = Number(e.target?.dataset?.line || 0);
    if (line > 0) focusEditorAt(el('new-protocol-template'), line, 1);
  });
  el('edit-protocol-template-gutter').addEventListener('click', e => {
    const line = Number(e.target?.dataset?.line || 0);
    if (line > 0) focusEditorAt(el('edit-protocol-template'), line, 1);
  });
  el('new-protocol-name').addEventListener('input', () => syncProtocolTemplateFromFields('new'));
  el('new-protocol-desc').addEventListener('input', () => syncProtocolTemplateFromFields('new'));
  el('new-protocol-type').addEventListener('change', () => syncProtocolTemplateFromFields('new'));
  el('edit-protocol-name').addEventListener('input', () => syncProtocolTemplateFromFields('edit'));
  el('edit-protocol-desc').addEventListener('input', () => syncProtocolTemplateFromFields('edit'));
  el('edit-protocol-type').addEventListener('input', () => syncProtocolTemplateFromFields('edit'));
  el('new-protocol-format-btn').addEventListener('click', () => formatProtocolTemplate('new'));
  el('edit-protocol-format-btn').addEventListener('click', () => formatProtocolTemplate('edit'));
  el('edit-protocol-id').addEventListener('change', loadEditProtocol);
  el('update-protocol-btn').addEventListener('click', updateProtocol);
  el('delete-protocol-btn').addEventListener('click', deleteProtocol);
  el('step-test-btn').addEventListener('click', runStepTest);

  el('print-agent-save').addEventListener('click', savePrintAgentConfig);
  el('print-agent-refresh').addEventListener('click', () => refreshPrintAgent(true));
  el('print-agent-poll-once').addEventListener('click', triggerPrintAgentPollOnce);
  el('print-agent-bartender-browse').addEventListener('click', browseBarTenderExecutable);
  el('print-agent-template-browse').addEventListener('click', browseTemplateFile);
  el('print-agent-template-apply').addEventListener('click', applyTemplateMapping);
  el('remote-print-submit').addEventListener('click', submitRemotePrintJob);
  el('remote-print-fill-three').addEventListener('click', () => fillRemotePrintExample(3));
  el('remote-print-fill-example').addEventListener('click', () => fillRemotePrintExample());
  el('remote-print-mode').addEventListener('change', () => {
    const batch = el('remote-print-mode').value === 'bartender_batch_v1';
    el('remote-print-mode-hint').textContent = batch
      ? '提交后会实际出纸。请按包装码编号从 001 起核对出纸顺序。份数按每条标签计算。'
      : '提交后会使用所选打印机实际出纸。';
    el('remote-print-fill-three').hidden = !batch;
    el('remote-print-fill-example').textContent = batch ? '填入 10 条示例' : '填入示例';
    fillRemotePrintExample();
  });
  el('remote-print-copy-url').addEventListener('click', copyRemotePrintURL);
  el('remote-print-copy-example').addEventListener('click', copyRemotePrintExample);
  [
    'remote-print-job-code',
    'remote-print-template-code',
    'remote-print-copies',
    'remote-print-printer-name',
    'remote-print-payload',
  ].forEach(id => {
    const node = el(id);
    if (!node) return;
    node.addEventListener('input', renderRemotePrintGuide);
    node.addEventListener('change', renderRemotePrintGuide);
  });
  [
    'print-agent-enabled',
    'print-agent-server-url',
    'print-agent-api-key',
    'print-agent-client-id',
    'print-agent-job-type',
    'print-agent-poll-interval',
    'print-agent-skip-before-startup',
    'print-agent-max-job-age',
    'print-agent-missing-created-at-policy',
    'print-agent-default-printer',
    'print-agent-bartender-exe',
    'print-agent-template-code',
    'print-agent-template-path',
    'print-agent-template-mappings',
  ].forEach(id => {
    const node = el(id);
    if (!node) return;
    node.addEventListener('input', markPrintAgentDirty);
    node.addEventListener('change', markPrintAgentDirty);
  });

  el('serial-refresh').addEventListener('click', refreshSerialPorts);
  el('serial-open').addEventListener('click', serialOpen);
  el('serial-close').addEventListener('click', serialClose);
  el('serial-send').addEventListener('click', serialSend);
  el('serial-clear').addEventListener('click', clearSerialLogs);
  el('workstation-save').addEventListener('click', saveWorkstation);
}

async function boot() {
  setupTabs();
  setupBackup(api);
  bindEvents();
  renderRemotePrintGuide();
  initProtocolEditors();
  await loadProtocolOptions();
  await refreshDashboardFallback();
  await refreshPrintAgent(true);
  openDashboardWS();
  await refreshSerialPorts();
  setInterval(() => {
    if (state.activeTab === 'dashboard') refreshDashboardFallback();
  }, 10000);
  setInterval(() => {
    if (state.activeTab === 'dashboard') refreshDashboardMetrics();
    if (state.activeTab === 'devices') refreshDevices();
    if (state.activeTab === 'control') refreshControlDevices();
    if (state.activeTab === 'device-debug') refreshDebugRuntime();
    if (!document.hidden && state.activeTab === 'print-agent') refreshPrintAgent();
    if (state.activeTab === 'serial-debug') refreshSerialRuntime();
  }, 1200);
}

boot();
