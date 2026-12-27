<template>
  <v-container fluid>
    <v-row>
      <v-col cols="12">
        <v-card>
          <v-card-title class="text-h6 d-flex align-center">
            <v-icon class="me-2" color="primary">mdi-bug</v-icon>
            Request Trace
          </v-card-title>
          <v-card-subtitle>
            Records the request and response headers of selected hostnames for a limited time (in memory only,
            cookie values and secrets are masked, bodies are not recorded)
          </v-card-subtitle>

          <v-card-text>
            <v-alert v-if="error" type="error" variant="tonal" class="mb-4" closable @click:close="error = ''">
              {{ error }}
            </v-alert>

            <v-row>
              <v-col cols="12" md="5">
                <v-select
                  v-model="form.hostnames"
                  :items="hostnames"
                  label="Hostnames"
                  multiple
                  chips
                  closable-chips
                  variant="outlined"
                  density="compact"
                  :disabled="status.active"
                  hide-details="auto"
                />
              </v-col>
              <v-col cols="12" md="4">
                <v-combobox
                  v-model="form.clientIps"
                  label="Client addresses (IP or CIDR)"
                  multiple
                  chips
                  closable-chips
                  variant="outlined"
                  density="compact"
                  :disabled="status.active || form.allClients"
                  :hint="clientHint"
                  persistent-hint
                />
                <v-switch
                  v-model="form.allClients"
                  label="All clients"
                  color="warning"
                  density="compact"
                  hide-details
                  :disabled="status.active"
                />
              </v-col>
              <v-col cols="12" md="3">
                <v-select
                  v-model="form.minutes"
                  :items="durations"
                  item-title="title"
                  item-value="value"
                  label="Duration"
                  variant="outlined"
                  density="compact"
                  :disabled="status.active"
                  hide-details="auto"
                />
              </v-col>
            </v-row>

            <div class="d-flex align-center ga-3">
              <v-btn v-if="!status.active" color="primary" prepend-icon="mdi-play" :disabled="!canStart" @click="start">
                Start trace
              </v-btn>
              <v-btn v-else color="error" prepend-icon="mdi-stop" @click="stop">Stop trace</v-btn>
              <v-btn variant="text" prepend-icon="mdi-delete" :disabled="entries.length === 0" @click="clear">
                Clear
              </v-btn>
              <v-chip v-if="status.active" color="success" prepend-icon="mdi-record-rec">
                Running, {{ remaining }} left
              </v-chip>
              <v-chip v-else-if="entries.length" variant="tonal">Stopped</v-chip>
              <v-spacer />
              <span class="text-caption">{{ entries.length }} entries</span>
            </div>

            <div v-if="status.active || status.seen" class="mt-4">
              <div class="text-caption text-medium-emphasis">
                {{ status.seen }} requests reached the gateway since the start,
                {{ status.entries }} matched the filter.
              </div>
              <v-alert
                v-if="status.unmatched && status.unmatched.length"
                type="warning"
                variant="tonal"
                density="compact"
                class="mt-2"
                title="Requests which did not match the filter"
              >
                <div v-for="u in status.unmatched" :key="u.hostname + u.client" class="text-body-2">
                  <strong>{{ u.client }}</strong> &rarr; {{ u.hostname }}: {{ u.reason }} ({{ u.count }}&times;, last {{ formatTime(u.last) }})
                </div>
                <div class="text-caption mt-1">
                  Stop the trace and add the client address which belongs to your browser.
                </div>
              </v-alert>
              <v-alert
                v-else-if="status.active && status.seen === 0"
                type="info"
                variant="tonal"
                density="compact"
                class="mt-2"
              >
                No request has reached the gateway yet. Established HTTP/2 connections and WebSockets don't
                produce new requests, reload the page in the browser.
              </v-alert>
            </div>
          </v-card-text>
        </v-card>
      </v-col>
    </v-row>

    <v-row v-if="entries.length">
      <v-col cols="12">
        <v-card>
          <v-table density="compact" hover>
            <thead>
              <tr>
                <th style="width: 2rem"></th>
                <th>Time</th>
                <th>Client</th>
                <th>Host</th>
                <th>Request</th>
                <th>Status</th>
                <th>Auth</th>
                <th class="text-right">ms</th>
              </tr>
            </thead>
            <tbody>
              <template v-for="e in sortedEntries" :key="e.id">
                <tr class="cursor-pointer" @click="toggle(e.id)">
                  <td><v-icon size="small">{{ expanded[e.id] ? 'mdi-chevron-down' : 'mdi-chevron-right' }}</v-icon></td>
                  <td class="text-no-wrap">{{ formatTime(e.time) }}</td>
                  <td class="text-no-wrap">{{ e.client }}</td>
                  <td class="text-no-wrap">{{ e.hostname }}</td>
                  <td class="text-break">
                    <v-chip v-if="isWebSocket(e)" size="x-small" color="purple" class="me-1">WS</v-chip>
                    {{ e.method }} {{ e.uri }}
                  </td>
                  <td>
                    <v-chip size="small" :color="statusColor(e)" variant="tonal">{{ statusText(e) }}</v-chip>
                  </td>
                  <td class="text-no-wrap">{{ e.auth || '' }}</td>
                  <td class="text-right">{{ e.pending ? '' : e.duration_ms }}</td>
                </tr>
                <tr v-if="expanded[e.id]">
                  <td></td>
                  <td colspan="7">
                    <div class="text-caption text-medium-emphasis mb-1">
                      {{ e.proto }}<span v-if="e.tls"> · {{ e.tls }}</span><span v-if="e.classification"> · {{ e.classification }}</span>
                    </div>
                    <div class="font-weight-bold">Request</div>
                    <pre class="trace-headers">{{ formatHeaders(e.request_headers) }}</pre>
                    <div class="font-weight-bold mt-2">Response</div>
                    <pre v-if="e.pending && !e.upgraded" class="trace-headers">(pending)</pre>
                    <pre v-else class="trace-headers">{{ formatHeaders(e.response_headers) }}</pre>
                  </td>
                </tr>
              </template>
            </tbody>
          </v-table>
        </v-card>
      </v-col>
    </v-row>
  </v-container>
</template>

<script>
import { apiGet, apiPost, apiDelete } from '../../../../shared/utils/homeassistant.js'

export default {
  name: 'TraceTab',
  props: {
    isActive: { type: Boolean, default: false }
  },
  data() {
    return {
      error: '',
      hostnames: [],
      detectedClient: '',
      status: { active: false, entries: 0, hostnames: [], client_ips: [] },
      entries: [],
      expanded: {},
      now: Date.now(),
      timer: null,
      form: {
        hostnames: [],
        clientIps: [],
        allClients: false,
        minutes: 30
      },
      durations: [
        { title: '5 minutes', value: 5 },
        { title: '15 minutes', value: 15 },
        { title: '30 minutes', value: 30 },
        { title: '60 minutes', value: 60 }
      ]
    }
  },
  computed: {
    canStart() {
      return this.form.hostnames.length > 0 && (this.form.allClients || this.form.clientIps.length > 0)
    },
    clientHint() {
      if (this.form.allClients) return 'The requests of all clients are recorded'
      if (this.detectedClient) {
        return `This browser seems to be ${this.detectedClient}. The gateway may see another address (IPv4/IPv6, VPN, ...)`
      }
      return ''
    },
    sortedEntries() {
      return [...this.entries].sort((a, b) => b.id - a.id)
    },
    remaining() {
      const ms = new Date(this.status.expires_at).getTime() - this.now
      if (!(ms > 0)) return '0:00'
      const s = Math.floor(ms / 1000)
      return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, '0')}`
    }
  },
  watch: {
    isActive: {
      immediate: true,
      handler(active) {
        if (active) {
          this.init()
          this.timer = setInterval(this.tick, 2000)
        } else if (this.timer) {
          clearInterval(this.timer)
          this.timer = null
        }
      }
    }
  },
  beforeUnmount() {
    if (this.timer) clearInterval(this.timer)
  },
  methods: {
    async init() {
      try {
        const [hostnames, client, status] = await Promise.all([
          apiGet('/api/trace/hostnames'),
          apiGet('/api/trace/client'),
          apiGet('/api/trace')
        ])
        this.hostnames = hostnames
        this.detectedClient = client.ip || ''
        this.applyStatus(status)
        if (!status.active && this.form.clientIps.length === 0 && this.detectedClient) {
          this.form.clientIps = [this.detectedClient]
        }
        await this.loadEntries(true)
      } catch (e) {
        this.error = e.message
      }
    },
    applyStatus(status) {
      this.status = status
      if (status.active) {
        this.form.hostnames = status.hostnames
        this.form.allClients = status.client_ips.length === 0
        this.form.clientIps = status.client_ips
      }
    },
    async tick() {
      this.now = Date.now()
      try {
        const status = await apiGet('/api/trace')
        this.applyStatus(status)
        await this.loadEntries(false)
      } catch (e) {
        this.error = e.message
      }
    },
    async loadEntries(full) {
      // Only fetch what is new. Entries which were still pending have to be
      // fetched again, as they are completed later.
      let since = 0
      if (!full && this.entries.length) {
        const pending = this.entries.filter(e => e.pending).map(e => e.id)
        since = pending.length ? Math.min(...pending) - 1 : Math.max(...this.entries.map(e => e.id))
      }
      const fresh = await apiGet(`/api/trace/entries?since=${since}`)
      if (full) {
        this.entries = fresh
        return
      }
      const byId = new Map(this.entries.map(e => [e.id, e]))
      for (const e of fresh) byId.set(e.id, e)
      let merged = [...byId.values()].sort((a, b) => a.id - b.id)
      // the server drops the oldest entries (ring buffer) or all of them (clear/start)
      if (merged.length > this.status.entries) {
        merged = merged.slice(merged.length - this.status.entries)
      }
      this.entries = merged
    },
    async start() {
      this.error = ''
      try {
        const status = await apiPost('/api/trace/start', {
          hostnames: this.form.hostnames,
          client_ips: this.form.allClients ? [] : this.form.clientIps,
          minutes: this.form.minutes
        })
        this.entries = []
        this.expanded = {}
        this.applyStatus(status)
        this.now = Date.now()
      } catch (e) {
        this.error = e.message
      }
    },
    async stop() {
      try {
        this.status = await apiPost('/api/trace/stop', {})
      } catch (e) {
        this.error = e.message
      }
    },
    async clear() {
      try {
        this.status = await apiDelete('/api/trace/entries')
        this.entries = []
        this.expanded = {}
      } catch (e) {
        this.error = e.message
      }
    },
    toggle(id) {
      this.expanded = { ...this.expanded, [id]: !this.expanded[id] }
    },
    isWebSocket(e) {
      return !!e.upgraded || e.request_headers.some(h => h.name.toLowerCase() === 'upgrade' && h.value.toLowerCase() === 'websocket')
    },
    statusText(e) {
      if (e.pending && !e.upgraded) return '…'
      if (e.upgraded && e.pending) return '101 open'
      return String(e.status)
    },
    statusColor(e) {
      if (e.pending && !e.upgraded) return 'grey'
      if (e.status >= 500) return 'error'
      if (e.status >= 400) return 'warning'
      if (e.status >= 300) return 'info'
      return 'success'
    },
    formatTime(t) {
      return new Date(t).toLocaleTimeString()
    },
    formatHeaders(headers) {
      return (headers || []).map(h => `${h.name}: ${h.value}`).join('\n')
    }
  }
}
</script>

<style scoped>
.trace-headers {
  font-family: monospace;
  font-size: 0.8rem;
  white-space: pre-wrap;
  word-break: break-all;
}
.cursor-pointer {
  cursor: pointer;
}
</style>
