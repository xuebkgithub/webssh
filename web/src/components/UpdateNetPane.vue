<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue'
import { NButton, NInput } from 'naive-ui'
import { ArrowDown, ArrowUp, Check, Plus, Trash, X } from '@lucide/vue'
import { api, ApiError, type UpdateTestResult } from '../api'

// 更新的下载方式：连不上 GitHub 时用的加速前缀和代理。只影响这台机器的更新。
// 约定见 docs/网络诊断与连接状态方案.md 第 6 节。

const emit = defineEmits<{ configured: [value: boolean] }>()

const EXAMPLE = 'https://gh-proxy.com/'

const loaded = ref(false)
const saved = reactive({ mirrors: [] as string[], proxy: '', url: '' })
const mirrors = ref<string[]>([])
const proxy = ref('')
const busy = ref(false)
const error = ref('')
const note = ref('')

const clean = (list: string[]) => list.map((m) => m.trim()).filter(Boolean)
const dirty = computed(() => clean(mirrors.value).join('\n') !== saved.mirrors.join('\n') || proxy.value.trim() !== saved.proxy)
// 更新源被改成了自己的服务器时，加速前缀不起作用。
const customSource = computed(() => !!saved.url && !saved.url.startsWith('https://github.com/'))

function adopt(s: { updateMirrors: string[]; updateProxy: string; updateUrl: string }) {
  saved.mirrors = s.updateMirrors ?? []
  saved.proxy = s.updateProxy ?? ''
  saved.url = s.updateUrl ?? ''
  mirrors.value = [...saved.mirrors]
  proxy.value = saved.proxy
  emit('configured', saved.mirrors.length > 0 || !!saved.proxy)
}

onMounted(async () => {
  try {
    adopt(await api.settings())
    loaded.value = true
  } catch (e) {
    error.value = (e as ApiError).message
  }
})

async function save() {
  busy.value = true
  error.value = ''
  note.value = ''
  try {
    adopt(await api.saveSettings({ updateMirrors: clean(mirrors.value), updateProxy: proxy.value.trim() }))
    note.value = '已保存，下一次检查更新时生效。'
  } catch (e) {
    error.value = (e as ApiError).message
  } finally {
    busy.value = false
  }
}

function move(i: number, step: number) {
  const j = i + step
  if (j < 0 || j >= mirrors.value.length) return
  const list = [...mirrors.value]
  ;[list[i], list[j]] = [list[j], list[i]]
  mirrors.value = list
}

// ---- 测试 ----
// 经某个来源读一次版本清单并验签。用的是输入框里现在的值，不用先保存。
const tests = reactive<Record<string, { busy: boolean; result?: UpdateTestResult; error?: string }>>({})
async function test(key: string, mirror: string) {
  const t = (tests[key] ??= { busy: false })
  t.busy = true
  t.error = undefined
  t.result = undefined
  try {
    t.result = await api.updateTest(mirror.trim(), proxy.value.trim())
  } catch (e) {
    t.error = (e as ApiError).message
  } finally {
    t.busy = false
  }
}
const ms = (v: number) => (v >= 1000 ? `${(v / 1000).toFixed(1)} 秒` : `${Math.round(v)} 毫秒`)
</script>

<template>
  <div class="net">
    <h3>下载方式</h3>
    <p class="hint">
      默认直接从 GitHub 下载。连不上或很慢时，可以填加速前缀，或者填一个代理。两样都只用于这台机器的更新。
    </p>
    <p v-if="error" class="callout error" role="alert">{{ error }}</p>

    <template v-if="loaded">
      <div class="label">加速前缀</div>
      <p class="hint">
        实际请求的地址是"前缀 + 完整的 GitHub 地址"。按从上到下的顺序尝试，都不行再直连。
      </p>
      <p v-if="customSource" class="callout warn">这台机器的更新源改成了 {{ saved.url }}，不是 GitHub，加速前缀不起作用。</p>
      <ul class="mirrors">
        <li v-for="(_, i) in mirrors" :key="i">
          <div class="row">
            <span class="ord num">{{ i + 1 }}</span>
            <NInput v-model:value="mirrors[i]" size="small" :placeholder="EXAMPLE" :input-props="{ spellcheck: false, 'aria-label': `加速前缀 ${i + 1}` }" />
            <NButton size="small" quaternary :disabled="i === 0" aria-label="上移" title="上移" @click="move(i, -1)"><ArrowUp :size="14" /></NButton>
            <NButton size="small" quaternary :disabled="i === mirrors.length - 1" aria-label="下移" title="下移" @click="move(i, 1)"><ArrowDown :size="14" /></NButton>
            <NButton size="small" :loading="tests[`m${i}`]?.busy" :disabled="!mirrors[i].trim() || tests[`m${i}`]?.busy" @click="test(`m${i}`, mirrors[i])">测试</NButton>
            <NButton size="small" quaternary aria-label="删除" title="删除" @click="mirrors.splice(i, 1)"><Trash :size="14" /></NButton>
          </div>
          <div v-if="tests[`m${i}`]?.result" class="res" :class="tests[`m${i}`].result!.ok ? 'ok' : 'bad'">
            <component :is="tests[`m${i}`].result!.ok ? Check : X" :size="13" />
            <template v-if="tests[`m${i}`].result!.ok">能用：读到版本 {{ tests[`m${i}`].result!.version }}，签名正确，用了 {{ ms(tests[`m${i}`].result!.ms) }}</template>
            <template v-else>不能用：{{ tests[`m${i}`].result!.error }}</template>
          </div>
          <div v-if="tests[`m${i}`]?.error" class="res bad">{{ tests[`m${i}`].error }}</div>
        </li>
      </ul>
      <div class="row add">
        <NButton size="small" :disabled="mirrors.length >= 8" @click="mirrors.push('')">
          <template #icon><Plus :size="14" /></template>
          添加
        </NButton>
        <NButton v-if="!mirrors.some((m) => m.trim() === EXAMPLE)" size="small" quaternary :disabled="mirrors.length >= 8" @click="mirrors.push(EXAMPLE)">
          填入示例 {{ EXAMPLE }}
        </NButton>
      </div>

      <div class="label">代理</div>
      <p class="hint">
        HTTP 或 SOCKS5，例如 <code>http://127.0.0.1:7890</code>、<code>socks5://用户:密码@主机:1080</code>。留空时沿用系统的
        <code>HTTPS_PROXY</code> 环境变量。
      </p>
      <div class="row">
        <NInput v-model:value="proxy" size="small" placeholder="不使用代理" :input-props="{ spellcheck: false, 'aria-label': '代理地址', autocomplete: 'off' }" />
        <NButton size="small" :loading="tests.direct?.busy" :disabled="tests.direct?.busy" @click="test('direct', '')">测试{{ proxy.trim() ? '代理' : '直连' }}</NButton>
      </div>
      <div v-if="tests.direct?.result" class="res" :class="tests.direct.result.ok ? 'ok' : 'bad'">
        <component :is="tests.direct.result.ok ? Check : X" :size="13" />
        <template v-if="tests.direct.result.ok">能用：不经加速前缀读到版本 {{ tests.direct.result.version }}，签名正确，用了 {{ ms(tests.direct.result.ms) }}</template>
        <template v-else>不能用：{{ tests.direct.result.error }}</template>
      </div>
      <div v-if="tests.direct?.error" class="res bad">{{ tests.direct.error }}</div>

      <p class="hint trust">
        加速站和代理都不需要信任：版本清单用程序内置的公钥验签，程序文件按清单里的 SHA-256 校验，内容被改过只会让更新失败。
        但对方能看到这台机器的 IP、它在更新 WebSSH，以及当前的版本号。
      </p>
      <p v-if="note" class="callout ok">{{ note }}</p>
      <div class="row save">
        <span v-if="dirty" class="hint">有未保存的改动</span>
        <NButton size="small" type="primary" :loading="busy" :disabled="busy || !dirty" @click="save">保存</NButton>
      </div>
    </template>
  </div>
</template>

<style scoped>
.net { margin-top: 18px; padding-top: 14px; border-top: 1px solid var(--line); }
h3 { margin: 0 0 4px; font-size: 13px; font-weight: 600; }
.label { margin: 14px 0 2px; font-size: 13px; }
.hint { margin: 2px 0 8px; }
.num { font-variant-numeric: tabular-nums; }
.mirrors { margin: 0; padding: 0; list-style: none; }
.mirrors li { margin-bottom: 8px; }
.row { display: flex; align-items: center; gap: 6px; }
.row.add { margin-top: 2px; }
.row.save { justify-content: flex-end; margin-top: 10px; gap: 12px; }
.row.save .hint { margin: 0; }
.ord { flex: none; width: 16px; text-align: right; font-size: 12px; color: var(--muted); }
.res { display: flex; align-items: flex-start; gap: 6px; margin: 4px 0 0 22px; font-size: 12px; overflow-wrap: anywhere; }
.res > svg { flex: none; margin-top: 2px; }
.res.ok { color: var(--ok); }
.res.bad { color: var(--danger); }
.row + .res { margin-left: 0; }
.trust { margin-top: 14px; }
code { font-size: 12px; }
</style>
