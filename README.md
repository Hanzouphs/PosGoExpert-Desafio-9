# Fechamento automático de leilões

Serviço de leilões em Go (Gin + MongoDB) com encerramento automático. Ao criar um leilão, o repositório grava o documento e dispara uma goroutine que, depois da duração configurada, atualiza o `status` para encerrado sem bloquear a requisição HTTP.

O projeto parte do laboratório [devfullcycle/labs-auction-goexpert](https://github.com/devfullcycle/labs-auction-goexpert).

## Como o fechamento funciona

A lógica fica em `internal/infra/database/auction/create_auction.go`.

1. `CreateAuction` insere o leilão no MongoDB com o status recebido da entidade. Um leilão novo nasce `Active` (`0`, aberto).
2. A função retorna em seguida. A goroutine roda em segundo plano e não usa o contexto da requisição, que é cancelado quando o handler termina.
3. A goroutine espera em um `time.NewTimer` com `select`. O timer é liberado com `defer timer.Stop()`.
4. Quando o prazo acaba, um contexto independente (`context.Background` com timeout) executa um `UpdateOne` filtrando pelo `_id` e fazendo `$set` de `status` para `auction_entity.Completed` (`1`, fechado).
5. Falha de atualização ou documento não encontrado vai para o logger do projeto. O fluxo não entra em pânico e não ignora o erro.

`*mongo.Collection` já é seguro para uso concorrente. A goroutine recebe só uma cópia do id, então não há estado compartilhado extra para proteger com mutex. O mapa de status dos lances, em `internal/infra/database/bid/create_bid.go`, continua protegido pelos mutexes que já existiam.

A duração é a mesma para o fechamento e para a validação de lances. `GetAuctionDuration` lê, nesta ordem:

| Ordem | Variável | Quando vale |
| --- | --- | --- |
| 1 | `AUCTION_DURATION` | Valor positivo aceito por `time.ParseDuration` (`200ms`, `20s`, `5m`) |
| 2 | `AUCTION_INTERVAL` | Usada se `AUCTION_DURATION` estiver ausente ou inválida |
| 3 | `5m` | Padrão quando nenhuma das duas é válida |

`getAuctionInterval` em `create_bid.go` chama `GetAuctionDuration`. Configurar qualquer uma das variáveis altera o prazo do fechamento e o prazo em que um lance ainda é aceito.

## Variáveis de ambiente

Definidas em `cmd/auction/.env` e repetidas no serviço `app` de `docker-compose.yml`:

```env
AUCTION_DURATION=20s
AUCTION_INTERVAL=20s
BATCH_INSERT_INTERVAL=20s
MAX_BATCH_SIZE=4
MONGODB_URL=mongodb://admin:admin@mongodb:27017/auctions?authSource=admin
MONGODB_DB=auctions
```

Mantenha `AUCTION_DURATION` e `AUCTION_INTERVAL` iguais. A primeira tem prioridade; a segunda existe porque o laboratório original já lia `AUCTION_INTERVAL` na rotina de lances.

O hostname `mongodb` funciona dentro do Docker Compose. Fora do Compose, aponte `MONGODB_URL` para `localhost`:

```bash
export MONGODB_URL='mongodb://admin:admin@localhost:27017/auctions?authSource=admin'
export MONGODB_DB=auctions
export AUCTION_DURATION=20s
export AUCTION_INTERVAL=20s
```

## Subir com Docker Compose

Na raiz do repositório:

```bash
docker compose up --build
```

O Compose sobe o MongoDB 7 com usuário `admin` / senha `admin`, espera o healthcheck e só então inicia a API na porta **8080**. A imagem da API usa Go 1.22 e o binário `/auction`. O arquivo `cmd/auction/.env` entra na imagem, e as variáveis do Compose cobrem duração e URL do banco.

Para encerrar:

```bash
docker compose down
```

## Testes

Os testes não precisam de um MongoDB em execução. Eles usam o deployment mock do driver (`mtest`) e conferem o comando real de `insert` (status aberto) e o `update` disparado pela goroutine (`_id` do leilão e `$set` de `status` para `Completed`).

Se existir um `mongod` acessível em `MONGODB_URL` ou em `mongodb://localhost:27017`, o teste de integração também cria um leilão de verdade, lê o status aberto e espera ele mudar para fechado sozinho. Sem servidor, esse caso é ignorado e o pacote continua passando.

```bash
go test -v -race ./...
```

Compilar:

```bash
go build ./...
```

## Exemplo com curl

Com a API no ar e `AUCTION_DURATION=20s`:

```bash
curl -i -X POST http://localhost:8080/auction \
  -H 'Content-Type: application/json' \
  -d '{
    "product_name": "Notebook Gamer",
    "category": "Eletronicos",
    "description": "Notebook em excelente estado, pouco uso",
    "condition": 1
  }'
```

A resposta de sucesso é `201 Created` e não devolve o corpo. Liste os leilões para copiar o `id`:

```bash
curl -s http://localhost:8080/auction?status=0
```

`status` no JSON: `0` é aberto (`Active`) e `1` é fechado (`Completed`). O repositório original só aplica filtro de status quando o valor é diferente de zero, então `status=0` lista todos os leilões. Logo depois da criação, o notebook aparece com `"status": 0`.

Consulte esse leilão pelo id:

```bash
curl -s http://localhost:8080/auction/COLE_O_ID_AQUI
```

Espere a duração configurada (20 segundos neste exemplo) e consulte de novo:

```bash
sleep 20
curl -s http://localhost:8080/auction/COLE_O_ID_AQUI
curl -s http://localhost:8080/auction?status=1
```

O mesmo leilão passa a `"status": 1` sem outra chamada de atualização. `GET /auction?status=1` lista apenas os encerrados.

O cadastro aceita `condition` `0`, `1` ou `2`. Use `1` para produto novo, como no exemplo.

## Rotas

| Método | Caminho | Uso |
| --- | --- | --- |
| `POST` | `/auction` | Cria um leilão aberto e agenda o fechamento |
| `GET` | `/auction?status=&category=&productName=` | Lista leilões |
| `GET` | `/auction/:auctionId` | Busca um leilão |
| `POST` | `/bid` | Registra um lance |
| `GET` | `/bid/:auctionId` | Lista lances do leilão |
| `GET` | `/auction/winner/:auctionId` | Lance vencedor |
| `GET` | `/user/:userId` | Busca usuário |
