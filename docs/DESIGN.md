> **Documento histórico.** Este é o design original (pt-BR). A documentação atual, em inglês,
> está em [docs/README.md](README.md); quando houver divergência, ela e o código prevalecem.

# capivaraflow — Documento de Design

> Status: **decisões fechadas** · Versão 0.2 · 2026-12-11

## 1. Visão

O capivaraflow é uma plataforma de automação de processos e de infraestrutura baseada em
**fluxos visuais** (no estilo n8n). A diferença é que o fluxo é **construído pela IA em
conversa com o usuário**: a pessoa descreve o que quer, a IA faz perguntas, monta o grafo no
canvas ao vivo, testa, lê os erros e corrige. O usuário acompanha tudo e também pode editar
na mão.

O foco é o **fluxo de trabalho**, não o chat. O chat é o meio, e o produto final é uma
automação que roda sozinha (cron, webhook, eventos).

### 1.1 Princípios

1. **A IA constrói, o motor executa.** Depois de publicado, o fluxo roda de forma
   determinística, sem chamar LLM, a menos que contenha um bloco de IA. Isso o torna barato,
   previsível e auditável.
2. **Binário único e autocontido.** Um executável Go serve a API REST, a interface web, o
   scheduler e os workers. Não há dependências externas obrigatórias (o SQLite é o padrão).
3. **Extensível sem recompilar.** As integrações de fábrica e as criadas pela IA ou pelo
   usuário usam o mesmo formato (manifesto). Nenhuma é cidadã de segunda classe.
4. **Seguro por padrão.** A IA nunca vê segredos, ações destrutivas exigem aprovação e tudo
   fica registrado na auditoria.
5. **Concorrente de verdade.** Ramos do grafo e itens de dados rodam em paralelo com
   goroutines, sob limites explícitos.
6. **Código simples de manter.** Pacotes pequenos com responsabilidade única, dependências
   por interface e composition root explícita (como no `brinks`).

## 2. Arquitetura geral

```
                          ┌───────────────── capivaraflow (binário único) ─────────────────┐
  Navegador ──HTTP/SSE──► │  api (chi)  ──►  services  ──►  store (bun) ──► SQLite/PG/MySQL │
                          │     │               │                                     │
  Webhooks  ────────────► │     │          ┌────┴─────┐                               │
                          │     │          │  agent   │──► llm (Claude/OpenAI/Ollama) │
  Cron      ─(interno)──► │  scheduler ──► │  engine  │──► nodes (registry)           │
                          │                │  queue   │──► workers (goroutines)       │
                          │                └────┬─────┘                               │
                          │                  eventbus ──► SSE (UI ao vivo)            │
                          │  ui (SvelteKit embutido via embed)                        │
                          └───────────────────────────────────────────────────────────┘
```

### 2.1 Subcomandos do binário

| Comando | Função |
|---|---|
| `capi local run` | Tudo em um processo: API, UI, scheduler e workers (padrão) |
| `capivaraflow worker` | Só executa a fila. Para escala horizontal futura com Postgres/MySQL |
| `capi local migrate [up\|down\|status]` | Gerencia as migrations |
| `capi local user create --admin` | Cria o primeiro usuário pela linha de comando |
| `capi version` | Mostra a versão |

O parsing dos subcomandos usa a biblioteca padrão (`flag`), sem framework de CLI.

## 3. Estrutura de diretórios

```
capivaraflow/
├── main.go                    # só chama app.Run()
├── Makefile
├── Dockerfile
├── docs/
├── internal/
│   ├── app/            # composition root: NewApp, Run, wiring de dependências
│   ├── cli/            # comandos cobra
│   ├── config/         # viper: flags > env > capivaraflow.yaml > padrões
│   ├── domain/         # entidades e regras puras (sem I/O)
│   │   ├── workflow/   # Workflow, Node, Edge, Version, validação de grafo
│   │   ├── execution/  # Execution, NodeRun, Status
│   │   ├── credential/
│   │   ├── user/              # User, Role, Workspace, permissões
│   │   └── conversation/
│   ├── service/  # casos de uso (orquestram domain + store + engine)
│   ├── store/    # repositórios (interfaces + implementação bun)
│   │   └── migrations/
│   ├── api/           # handlers HTTP finos, DTOs, middlewares, SSE
│   ├── auth/          # sessões, API keys, RBAC, hashing argon2id
│   ├── engine/        # executor de grafo, expressões, contexto de dados
│   ├── queue/         # fila persistida + pool de workers
│   ├── scheduler/     # cron, polling, registro de webhooks
│   ├── eventbus/      # pub/sub interno (canais) para SSE
│   ├── nodes/         # registry + tipos de nó
│   │   ├── core/      # trigger manual, IF, Switch, Merge, Set, Loop, Wait, Code...
│   │   ├── native/    # integrações em Go: ssh, smtp, postgres, kafka...
│   │   ├── manifest/  # runtime de manifestos declarativos
│   │   ├── catalog/   # manifestos YAML embutidos (go:embed)
│   │   ├── script/    # sandbox JS (goja)
│   │   └── mcp/       # cliente MCP: ferramentas viram nós
│   ├── agent/         # harness: loop, ferramentas, modos, permissões
│   ├── llm/           # interface Provider + anthropic, openai, ollama, compat
│   ├── crypto/        # cofre de credenciais (AES-256-GCM)
│   ├── audit/
│   └── ui/       # embed do build SvelteKit + handler SPA
│       └── web/  # projeto SvelteKit
└── test/         # testes de integração (matriz de bancos)
```

**Regras de dependência:** `domain` não importa nada interno. `service` depende de
interfaces (repositórios, engine, llm), nunca de implementações. Só `app` conhece todas as
implementações concretas e faz a montagem.

## 4. Sistema de nós (integrações)

### 4.1 Interface única

```go
type Node interface {
    Descriptor() Descriptor
    Execute(ctx context.Context, in Input) (Output, error)
}

type Descriptor struct {
    Type        string        // "telegram.sendMessage"
    Version     int
    DisplayName i18n.Text
    Category    string        // "communication", "infra", "logic", "ai", ...
    Icon        string
    Kind        Kind          // Trigger | Action | Logic
    Risk        Risk          // Read | Write | Destructive
    Params      []ParamSpec   // gera o formulário na UI e o schema para a IA
    Inputs      []PortSpec
    Outputs     []PortSpec    // ex.: IF tem "true" e "false"
    Credentials []string      // tipos de credencial aceitos
}
```

O motor e a IA só conhecem essa interface. A origem do nó é transparente para os dois.

### 4.2 Camadas de implementação

| Camada | Onde fica | Quando usar |
|---|---|---|
| **Core** (Go) | `nodes/core` | Lógica e controle de fluxo |
| **Nativa** (Go) | `nodes/native` | Protocolos que não são REST: SSH, SMTP/IMAP, bancos, filas, S3 |
| **Manifesto embutido** | `nodes/catalog/*.yaml` (embed) | Integrações REST de fábrica (a maioria) |
| **Manifesto do usuário** | banco de dados | Integrações criadas pela IA ou pelo usuário |
| **Script** | goja (JS) | Bloco Code e transformações customizadas |
| **MCP** | servidores MCP configurados | Ferramentas externas viram nós |
| **WASM** (futuro) | wazero | Plugins compilados de terceiros, em sandbox |

### 4.3 Formato do manifesto (exemplo)

```yaml
integration: telegram
version: 1
displayName: { en: Telegram, pt-BR: Telegram, es: Telegram }
icon: telegram
category: communication
baseUrl: https://api.telegram.org/bot{{ $credential.token }}
credential:
  type: telegramApi
  fields:
    - { name: token, type: secret, required: true }
rateLimit: { requests: 30, per: 1s }
operations:
  - id: sendMessage
    displayName: { en: Send message, pt-BR: Enviar mensagem, es: Enviar mensaje }
    risk: write
    request:
      method: POST
      path: /sendMessage
      body:
        chat_id: "{{ $params.chatId }}"
        text: "{{ $params.text }}"
        parse_mode: "{{ $params.parseMode }}"
    params:
      - { name: chatId, type: string, required: true }
      - { name: text, type: string, required: true, multiline: true }
      - { name: parseMode, type: options, options: [HTML, Markdown, MarkdownV2], default: HTML }
    output:
      select: "$response.body.result"
    pagination: null
```

O runtime de manifestos cuida de autenticação (API key, Bearer, Basic, OAuth2, header
customizado), paginação (cursor, offset, link header), retries com backoff, rate limit,
templating e mapeamento de saída. Os manifestos são validados por JSON Schema ao carregar.

### 4.4 Política de licença

O catálogo do n8n serve **apenas como referência de quais integrações oferecer**. O código
do n8n usa a *Sustainable Use License* e **não será copiado**. Toda integração é
implementada a partir da documentação pública da API correspondente.

## 5. Motor de execução

### 5.1 Modelo de dados

Como no n8n, os dados trafegam como uma **lista de itens JSON**. Cada nó recebe os itens das
entradas e produz itens em cada saída. Arquivos binários são guardados em um armazenamento
de blobs (disco local por padrão, S3 opcional) e referenciados nos itens.

### 5.2 Expressões

Parâmetros aceitam expressões `{{ ... }}` em **JavaScript**, como no n8n, avaliadas com
**goja** (interpretador JS em Go puro, licença MIT). O bloco Code usa o mesmo runtime.

**Variáveis disponíveis:**
- `$json`: item atual
- `$input`: itens de entrada
- `$node["Nome"].json`: saída de outro nó
- `$env`: somente as variáveis permitidas pelo administrador
- `$now` / `$today`: datas
- `$execution`: dados da execução
- `$vars`: variáveis do workspace

Também há uma biblioteca de helpers (datas, strings, formatação, hashing) disponível nas
expressões e no Code.

**Desempenho:**
- **Caminho rápido nativo:** expressões que são só acesso a campo (`{{ $json.cliente.nome }}`,
  o caso mais comum) são resolvidas direto em Go, sem passar pelo interpretador.
- **Compilação em cache:** cada expressão é compilada uma vez (`goja.Compile`) e reutilizada
  em todos os itens.
- **Pool de runtimes** (`sync.Pool`): evita criar um interpretador por avaliação. Cada
  worker usa os seus, já que um runtime goja não é thread-safe.

**Sandbox:**
- Sem `require`, sistema de arquivos, rede ou processos: só os objetos que o motor injeta.
- Timeout por avaliação, aplicado com `runtime.Interrupt`, mata loops infinitos.
- Limite de tamanho de saída e de número de itens por nó. O goja não limita memória
  diretamente, então esses limites e o timeout são a proteção.
- Os segredos não são expostos ao JS. `$credential` só existe no runtime dos manifestos.

**Validação:** quando a IA cria ou edita um nó, as expressões passam por uma checagem de
sintaxe (compilação) antes de qualquer execução, e os erros voltam para o agente se
corrigir.

**Compatibilidade:** usar a mesma sintaxe do n8n deixa aberta uma funcionalidade futura de
**importar workflows do n8n** (JSON). As expressões viriam quase sem conversão.

### 5.3 Execução do grafo e concorrência

- O grafo é validado como DAG (laços só por nós de Loop explícitos).
- **Agendamento por prontidão:** um nó dispara em uma goroutine assim que todas as entradas
  obrigatórias estão prontas. Ramos independentes rodam em paralelo (`errgroup` +
  semáforo, com limite por execução).
- **Paralelismo por item:** nós podem processar itens em paralelo com concorrência
  configurável (padrão 1, preservando a ordem).
- **Cancelamento:** cada execução tem um `context.Context`, o que dá o botão "parar",
  timeout por nó e por execução, e shutdown limpo.
- **Erros:** retry por nó (tentativas, backoff), "continuar em caso de erro" e um
  *error workflow* opcional por fluxo.
- **Rate limit por credencial** com `x/time/rate`, compartilhado entre execuções.

### 5.4 Fila e workers

- Toda execução vira um registro `queued` no banco antes de rodar, para que sobreviva a
  quedas do processo.
- Um dispatcher alimenta um canal com tamanho limitado, consumido por um **pool de N
  workers** (goroutines), com backpressure.
- No Postgres e no MySQL, o consumo usa `SELECT ... FOR UPDATE SKIP LOCKED`, o que permite
  vários processos `capivaraflow worker`. No SQLite há um único processo, e a coordenação é feita
  em memória.
- Os resultados de cada nó (`node_runs`) são gravados em lote, para não saturar o SQLite.
- Política de retenção: purga automática de execuções antigas, configurável.

### 5.5 Eventos ao vivo

O `eventbus` é um pub/sub em memória com canais. A engine e o agente publicam eventos
(`node.started`, `node.finished`, `workflow.patched`, `agent.message.delta`...). A API
expõe esses eventos via **SSE**, filtrados por workspace e permissão.

## 6. Agente (o harness)

### 6.1 Loop

1. O usuário envia uma mensagem em uma conversa ligada a um workflow.
2. O agente monta o contexto: system prompt, workflow atual (serializado de forma
   compacta), credenciais disponíveis (só nomes e tipos), histórico resumido e modo atual.
3. O LLM responde com streaming, alternando texto e chamadas de ferramentas.
4. As ferramentas são executadas (respeitando as permissões) e os resultados voltam ao LLM.
5. Cada alteração no grafo é um **patch atômico** que gera uma revisão do rascunho e um
   evento SSE: o canvas atualiza ao vivo e é possível desfazer.

### 6.2 Ferramentas do agente

| Ferramenta | Função | Risco |
|---|---|---|
| `search_node_types` / `get_node_type` | Busca no catálogo, para não pôr centenas de nós no prompt | leitura |
| `get_workflow` | Estado atual do rascunho | leitura |
| `apply_patch` | Adicionar, remover ou alterar nós e conexões (operações em lote) | edição |
| `ask_user` | Perguntas estruturadas (múltipla escolha, texto, formulário) renderizadas como card | — |
| `list_credentials` / `request_credential` | Lista nomes. Pede ao usuário para cadastrar via formulário seguro | leitura |
| `create_integration` | Cria ou atualiza um manifesto de integração | edição |
| `fetch_docs` | Lê a documentação de uma API (URL) para criar integrações | leitura |
| `pin_data` | Define dados fixos de teste em um nó | edição |
| `run_node` / `run_workflow` | Executa com dados fixados (dry-run) ou de verdade | conforme o risco dos nós |
| `get_execution` | Lê o resultado ou erro de cada nó para se autocorrigir | leitura |

Publicar o workflow **nunca** é uma ferramenta do agente: só o usuário publica.

### 6.3 Modos de operação (escolha do usuário, por conversa)

| Modo | Comportamento |
|---|---|
| **Planejar** | Só conversa, pergunta e propõe um plano. Não altera o canvas |
| **Perguntar antes** | Cada patch aparece como proposta (diff no canvas) e espera aprovação |
| **Autônomo** | Aplica patches no rascunho livremente |

Ortogonal ao modo, uma **política de execução** decide o que o agente pode executar sem
perguntar. Padrão: nós `read` são livres, `write` exigem confirmação e `destructive`
(SSH, comandos, deletes) sempre exigem confirmação, com o comando exato mostrado.

### 6.4 Segurança do agente

- Os dados vindos de APIs externas durante os testes são tratados como **não confiáveis**
  (risco de prompt injection). Eles não ganham permissões e passam pela mesma política.
- Segredos nunca entram no contexto do LLM: a resolução de `$credential` acontece só no
  runtime do nó.
- Toda ação do agente vai para a auditoria (quem, qual conversa, qual ferramenta, qual
  resultado).

## 7. Provedores de LLM

```go
type Provider interface {
    Name() string
    Models(ctx context.Context) ([]Model, error)
    Stream(ctx context.Context, req Request) (<-chan Event, error) // texto, tool calls, uso
}
```

- **Nativos:** Anthropic (Claude), OpenAI (ChatGPT) e Ollama (local).
- **Compatíveis com OpenAI:** OpenRouter, Groq, DeepSeek, Mistral, LM Studio, vLLM etc.,
  via base URL configurável.
- **Futuro:** Gemini nativo.
- Os provedores são cadastrados pela UI (chave criptografada no cofre), com um modelo
  padrão por workspace e escolha por conversa.
- Contabilização de tokens e custo por conversa, workspace e usuário.
- Os mesmos provedores alimentam os **nós de IA dentro dos fluxos** (LLM, classificador,
  extrator, AI Agent com ferramentas).

## 8. Triggers e agendamento

| Trigger | Implementação |
|---|---|
| Manual | Botão na UI ou API |
| Cron | Scheduler interno (`robfig/cron/v3`) com timezone por workflow |
| Webhook | `POST/GET /webhook/{path}` (produção) e `/webhook-test/{path}` (teste) |
| Polling | O nó guarda um cursor e o scheduler consulta periodicamente |
| Eventos de integração | IMAP IDLE, consumidores Kafka/AMQP/MQTT, Alertmanager |
| Outro workflow | Bloco "Execute Workflow" (subfluxos) |

Só versões **publicadas** são ativadas pelos triggers automáticos.

## 9. Credenciais e segurança

- **Envelope encryption** (como Grafana e Windmill): cada workspace tem sua chave de dados
  (AES-256-GCM), guardada no banco cifrada pela **chave mestra**. Cada valor cifrado leva o
  id da chave e fica preso ao workspace (dado associado do GCM).
- A chave mestra vem só de `CAPIVARAFLOW_MASTER_KEY` ou `CAPIVARAFLOW_MASTER_KEY_FILE` (secrets do
  Docker/Kubernetes); nunca é gerada nem gravada pelo capivaraflow. Sem ela o servidor não sobe;
  com a chave errada, também não (erro claro na partida).
- `capi local keygen` gera uma chave; `capi local rotate-master-key` recifra só as chaves de
  dados com uma chave mestra nova.
- Credenciais são escopadas por workspace e podem ser compartilhadas com usuários
  específicos.
- O SSH usa `golang.org/x/crypto/ssh`, com verificação de host key (known_hosts por
  credencial), allowlist de hosts opcional e auditoria de cada comando.
- O bloco "Execute Command" (shell local) fica **desligado por padrão** e é habilitado por
  configuração do administrador.

## 10. Autenticação e autorização

- **Senhas:** argon2id.
- **Web:** sessão em cookie `HttpOnly`, `Secure` e `SameSite=Lax`, com proteção CSRF.
- **API:** API keys por usuário com escopos, enviadas no header `Authorization: Bearer`.
- **Workspaces:** fluxos, credenciais e conversas pertencem a um workspace.
- **Papéis por workspace:**

| Papel | Pode |
|---|---|
| owner | Tudo, inclusive excluir o workspace e gerenciar a cobrança de tokens |
| admin | Gerenciar membros, credenciais e configurações |
| editor | Criar e editar fluxos, conversar com a IA, executar |
| viewer | Ver fluxos e execuções |

- Há também uma flag global de **instance admin** (configurações da instância, usuários e
  recursos perigosos como o shell local).
- O primeiro acesso abre um assistente de setup que cria o owner.
- **Futuro:** OIDC/SSO e 2FA (TOTP).

## 11. Banco de dados

### 11.1 Estratégia multi-banco

- ORM/query builder: **uptrace/bun**, com dialetos para SQLite, Postgres e MySQL/MariaDB.
- SQLite via `modernc.org/sqlite` (Go puro), o que mantém `CGO_ENABLED=0`, em modo WAL.
- Seleção por `CAPIVARAFLOW_DB_DRIVER` (`sqlite` | `postgres` | `mysql`) e `CAPIVARAFLOW_DB_DSN`.
- **Portabilidade:** IDs UUIDv7 armazenados como texto, JSON em coluna texto/JSON (via
  bun), timestamps em UTC e nada de recurso exclusivo de um banco na camada de domínio.
- **Migrations:** migrator do bun em Go, embutido no binário e executado automaticamente
  no `serve` (desativável). Quando um dialeto precisar de SQL específico, a migration se
  ramifica por dialeto.
- **CI:** a suíte de testes do `store` roda contra os três bancos (Postgres e MariaDB em
  containers).

### 11.2 Modelo de dados (inicial)

| Tabela | Conteúdo |
|---|---|
| `users`, `sessions`, `api_keys` | Identidade e acesso |
| `workspaces`, `workspace_members` | Multi-tenancy e papéis |
| `workflows` | Metadados, rascunho atual e versão publicada |
| `workflow_versions` | Snapshots imutáveis (grafo JSON), autor (usuário ou agente) |
| `executions` | Status, trigger, versão, início e fim, erro |
| `node_runs` | Entrada, saída, erro e duração por nó e por execução |
| `credentials` | Tipo, nome e dados criptografados |
| `integrations` | Manifestos criados pelo usuário ou pela IA |
| `conversations`, `messages` | Chat com o agente, tool calls e uso de tokens |
| `llm_providers` | Provedores configurados |
| `webhooks`, `schedules` | Registro de triggers ativos |
| `variables` | Variáveis por workspace |
| `audit_log` | Auditoria |
| `settings` | Configurações da instância |

## 12. API REST

Prefixo `/api/v1`, JSON, erros no formato padrão `{ "error": { "code", "message", "details" } }`
com códigos estáveis (traduzidos no frontend).

| Recurso | Rotas principais |
|---|---|
| Auth | `POST /auth/login`, `/auth/logout`, `GET /auth/me`, `POST /setup` |
| Usuários | `/users`, `/api-keys` |
| Workspaces | `/workspaces`, `/workspaces/{id}/members` |
| Workflows | `/workflows`, `/workflows/{id}`, `/{id}/versions`, `/{id}/publish`, `/{id}/run` |
| Execuções | `/executions`, `/executions/{id}`, `/{id}/stop`, `/{id}/retry` |
| Nós | `/node-types`, `/node-types/{type}` |
| Integrações | `/integrations` (CRUD de manifestos) |
| Credenciais | `/credentials`, `/credential-types` |
| Conversas | `/conversations`, `POST /conversations/{id}/messages` (resposta em SSE), `/approve` |
| Eventos | `GET /events` (SSE, filtrável por workflow e execução) |
| LLM | `/llm/providers`, `/llm/models` |
| Sistema | `/health`, `/metrics` (Prometheus), `/settings` |
| Público | `/webhook/{path}`, `/webhook-test/{path}` |

Uma especificação OpenAPI será gerada e mantida em `docs/openapi.yaml`.

## 13. Frontend

### 13.1 Stack

| Item | Escolha |
|---|---|
| Framework | SvelteKit (Svelte 5, runes) com `adapter-static` (SPA embutida no binário) |
| Estilo | Tailwind CSS v4 + shadcn-svelte (bits-ui) |
| Canvas | `@xyflow/svelte` (Svelte Flow) + auto-layout com ELK (`elkjs`) |
| i18n | Paraglide JS (en, pt-BR, es) |
| Ícones | `@lucide/svelte` + ícones de marca das integrações |
| Editor de código | CodeMirror 6 (bloco Code, JSON, expressões com autocomplete) |
| Toasts / tema | svelte-sonner / mode-watcher (claro e escuro) |
| Gerenciador de pacotes | bun |

### 13.2 Telas

1. **Setup e Login**
2. **Workflows:** lista com status, último run e trigger
3. **Editor (tela principal):**
   - Centro: canvas com os nós aparecendo e se animando quando a IA edita, além do
     destaque do nó em execução.
   - Painel direito: chat com a IA (seletor de modo e de modelo, cards de pergunta, cards
     de aprovação com diff).
   - Inspector: formulário do nó selecionado, gerado a partir do `Descriptor`.
   - Painel inferior: execuções com entrada e saída por nó (tabela, JSON e binário).
   - Barra superior: rascunho ou publicado, histórico de versões, desfazer, publicar.
4. **Execuções:** histórico global com filtros
5. **Credenciais**
6. **Integrações:** catálogo e editor de manifestos
7. **Configurações:** provedores de LLM, workspace, membros, API keys, instância

## 14. Configuração e observabilidade

- **Configuração:** **viper**: flags > variáveis `CAPIVARAFLOW_*` > `capivaraflow.yaml` > padrões
  (exemplo em `deploy/config.example.yaml`; `capi local config` mostra o efetivo). CLI com **cobra**
  (`serve`, `migrate [status]`, `user create`, `config`, `version`, `completion`).
  Endereço padrão: `127.0.0.1:7731`.
- **Logs:** `log/slog` (texto em dev, JSON em produção).
- **Métricas:** Prometheus em `/metrics` (execuções, duração, fila, tokens).
- **Futuro:** traces OpenTelemetry.
- **Distribuição:** binário estático (linux/darwin/windows, amd64/arm64) e imagem Docker
  distroless.

## 15. Roadmap

| Fase | Entregas |
|---|---|
| **0. Fundação** | Estrutura, config, store bun nos 3 dialetos + migrations, auth/RBAC, shell do frontend (layout, login, setup, i18n, tema), CI com matriz de bancos, Dockerfile |
| **1. Fatia vertical** | Engine DAG + expressões. Nós: Manual Trigger, HTTP Request, Set, IF, Switch, Merge, Code, Wait. Agente com Claude/OpenAI/Ollama montando e testando fluxos com o canvas ao vivo. Histórico de execuções |
| **2. Produção** | Cron, webhook, publicação e versões, cofre de credenciais, fila persistida, retries, error workflow, rate limit |
| **3. Integrações (onda 1)** | Runtime de manifestos + comunicação, dados e IA |
| **4. Infraestrutura (onda 2)** | SSH, comandos, AWX, Jenkins, CI/CD, Kubernetes, AWS... |
| **5. Extensibilidade** | Integrações criadas pela IA, MCP, templates, WASM |
| **6. Escala e polimento** | Modo `worker`, OIDC, 2FA, OpenTelemetry, ondas 3+ |

### 15.1 Ondas de integrações

**Onda 1: comunicação, dados e IA**
- Webhook, HTTP Request, RSS
- Telegram, Slack, Discord, WhatsApp Business, Twilio
- E-mail (SMTP/IMAP), Gmail, Google Sheets, Google Drive, Google Calendar
- Notion, Airtable, GitHub, GitLab
- Postgres, MySQL, MongoDB, Redis
- Nós de IA: LLM, AI Agent, classificador, extrator

**Onda 2: infraestrutura**
- SSH, Execute Command, SFTP/FTP
- AWX/Ansible Tower, Jenkins, GitHub Actions, GitLab CI
- Kubernetes, Docker, Terraform Cloud
- AWS (S3, EC2, Lambda, SNS, SQS, CloudWatch), Proxmox, HashiCorp Vault
- Prometheus/Alertmanager, Grafana, PagerDuty, Opsgenie
- Kafka, RabbitMQ, MQTT

**Onda 3: negócios**
- Jira, Linear, Trello, Asana, ClickUp
- HubSpot, Pipedrive, Salesforce, Zendesk
- Stripe, Shopify, WooCommerce
- Microsoft 365 (Teams, Outlook, Excel, OneDrive), Dropbox, Calendly

**Onda 4+:** o restante do catálogo de referência, sob demanda.

## 16. Decisões

### 16.1 Tomadas

| Tema | Decisão |
|---|---|
| Licença | Privado por enquanto, **com plano de abrir o código**. Só entram dependências com licença permissiva (MIT, BSD, Apache-2.0, MPL-2.0). Nada de AGPL, SSPL ou licenças "source-available" |
| Endereço padrão | `127.0.0.1:7731` (configurável por `CAPIVARAFLOW_ADDRESS` / `CAPIVARAFLOW_PORT`) |
| Arquivos binários | Disco local por padrão (`data/blobs`), com S3/MinIO opcional na fase 2 |
| Expressões | JavaScript (goja), igual ao n8n, com caminho rápido nativo para acesso a campos (ver 5.2) |
