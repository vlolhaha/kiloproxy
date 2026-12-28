# Kilo Router

OpenAI-compatible router cho Kilo Free (`https://api.kilo.ai/api/gateway`). Model công khai: `auto/asnyctas` và `auto/auto` (cùng trỏ về một model gốc đã ẩn).
Router thử **local IP trước**, gặp `429` thì đổi sang proxy sống, rồi Tor; local IP tự quay lại ưu tiên sau 1 giờ.
Có web UI quản lý proxy, tool lọc proxy viết bằng Go (tích hợp trong cùng binary) và xử lý nhiều request đồng thời.

## Build

Yêu cầu Go 1.22+.

```bash
./build.sh          # tạo bin/kiloproxy
# hoặc
go build -o bin/kiloproxy .
```

Binary duy nhất `bin/kiloproxy` gồm server, web UI (nhúng sẵn) và tool lọc proxy.

## Chạy

```bash
./bin/kiloproxy -port 3002
```

Mở web UI: `http://localhost:3002`.

Biến môi trường (tùy chọn): `PORT` (mặc định 3002), `DATA_DIR` (mặc định `data`), `KILO_BASE`, `KILO_KEY`,
`TOR_ADDR`, `TOR_CONTROL`, `TOR_PASSWORD`, `TOR_COOKIE_FILE`, `CHECK_URL`. Xem thêm mục Deploy lên Railway.
State được lưu ở `data/state.json` (proxy, cài đặt, cooldown local, thống kê).

## Chạy trên Termux (Android)

Repo có sẵn binary tĩnh: `dist/kiloproxy-termux-arm64` (aarch64), `dist/kiloproxy-termux-armv7` (armv7)
và `dist/kiloproxy-linux-amd64`. Dùng `start.sh`:

```bash
pkg install -y git
git clone https://github.com/vlolhaha/kiloproxy.git
cd kiloproxy
./start.sh
```

`start.sh` tự chọn binary đúng CPU, giữ wake-lock Termux và chạy ở cổng 3002 (đổi bằng `PORT=... ./start.sh`).
State lưu ở `~/.kiloproxy/state.json`. Dùng `REBUILD=1 ./start.sh` để build lại bằng Go
(script tự cài Go nếu chưa có). Không cần build gì thêm.

## Cấu hình opencode / client

```json
{
  "$schema": "https://opencode.ai/config.json",
  "providers": {
    "kilofree": {
      "name": "Kilo Free",
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {
        "baseURL": "http://localhost:3002",
        "apiKey": "anonymous"
      },
      "models": {
        "auto/asnyctas": {},
        "auto/auto": {}
      }
    }
  }
}
```

Router nhận cả `/chat/completions` và `/v1/chat/completions` (cùng mọi path khác, trừ `/api/`),
tự chuyển tiếp tới upstream. Hỗ trợ stream SSE. Header phản hồi `X-Kilo-Proxy-Egress` cho biết request đi qua
`local`, `proxy <host>` hay `tor`. Có thể đặt `baseURL` là router này cho bất kỳ client OpenAI-compatible nào.

## Model và alias

- `auto/asnyctas` và `auto/auto` là 2 tên công khai, cùng trỏ về model gốc `kilo-auto/free` trên upstream.
- `/v1/models` và `/models` chỉ trả về 2 alias trên; model gốc bị ẩn khỏi danh sách.
- Request dùng alias được đổi `model` thành `kilo-auto/free` trước khi gửi upstream (các field khác giữ nguyên).
- Phản hồi (JSON và SSE) được đổi `model` về alias client đã gửi.

## Cơ chế chọn egress

1. **Local IP** luôn được ưu tiên khi chưa bị cooldown.
2. Khi upstream trả `429` cho local: local bị tạm nghỉ (mặc định 3600 giây, tự quay lại ưu tiên khi hết giờ),
   request hiện tại tự retry qua egress kế tiếp.
3. **Proxy**: chọn round-robin trong các proxy `alive` (đã lọc sống) và không trong cooldown 429.
   Proxy nào bị `429` bị tạm nghỉ (mặc định 90 giây), request đổi sang proxy khác.
   Proxy lỗi kết nối bị đánh dấu chết sau `removeAfter` lần lỗi và bị xoá.
4. **Tor** (nếu bật): dùng SOCKS `127.0.0.1:9050`. Khi Tor exit bị `429`, router gửi `SIGNAL NEWNYM`
   qua control port (mặc định `127.0.0.1:9051`) để đổi circuit rồi thử lại qua Tor (tối đa `torRetries` lần).
5. Hết đường mới trả `429`/`503` về client. Request không bị tính trùng; nội dung body được giữ để retry an toàn.

Mỗi request được xử lý độc lập, client/transport được dùng chung an toàn (pool kết nối), nên nhiều client gọi
cùng lúc đều chạy song song.

## Proxy

Định dạng nhập (mỗi dòng một proxy):

```
http://host:port
https://user:pass@host:port
socks5://user:pass@host:port
socks5h://host:port
socks4://host:port
socks4a://user@host:port
host:port
user:pass@host:port
host:port:user:pass
```

- `http`/`https`: HTTP proxy (hỗ trợ CONNECT cho HTTPS upstream, tự xác thực Basic từ user:pass).
- `socks5`, `socks5h`, `socks5s`, `socks5` có user/pass: SOCKS5 (RFC 1928/1929), tên miền được gửi cho proxy phân giải.
- `socks4`, `socks4a`, `socks4s`: SOCKS4/4a (tự dùng 4a khi đích là tên miền), username lấy từ URL.
- Không ghi scheme thì mặc định là `http`.

## Lọc proxy sống / xoá proxy chết

- Trong web UI: nút **Thêm proxy** (dán danh sách), **Import từ file** (chọn file `.txt`/`.csv`, tối đa 8 MB, thêm ngay),
  nút **Kiểm tra tất cả** (kiểm tra ngay) và **Xoá proxy chết** (xoá tay).
- Tự động: sau khi thêm proxy, router kiểm tra ngay; sau đó lọc định kỳ theo `checkIntervalSec` (mặc định 300 giây).
- Mỗi proxy được kiểm tra bằng HTTP GET tới `checkURL` (mặc định `https://api.kilo.ai/api/gateway/models`) qua chính proxy đó.
  Có phản hồi HTTP < 500 (trừ 407) là sống. Chết `removeAfter` lần liên tiếp (mặc định 2) thì bị xoá khỏi danh sách.
- Proxy bị lỗi kết nối thật khi đang phục vụ cũng tăng bộ đếm lỗi; đủ ngưỡng thì xoá ngay.

### Tool lọc độc lập (Go)

```bash
./bin/kiloproxy check -f proxies.txt -o alive.txt -c 100 -timeout 10s
# hoặc đọc stdin, in proxy sống ra stdout
cat proxies.txt | ./bin/kiloproxy check -url https://api.kilo.ai/api/gateway/models > alive.txt
```

`-f` file đầu vào, `-o` file đầu ra (mặc định stdout), `-url` URL kiểm tra, `-c` số luồng song song, `-timeout` timeout mỗi proxy.
Proxy sống giữ nguyên thứ tự đầu vào; proxy chết và dòng lỗi bị loại (dòng lỗi in ra stderr).

## Tor

Cài Tor và bật SOCKS + control port trong `torrc`:

```
SocksPort 9050
ControlPort 9051
CookieAuthentication 1
```

Router tự đọc cookie (`/run/tor/control.authcookie`, `/var/run/tor/control.authcookie`,
`/var/lib/tor/control_auth_cookie`) hoặc dùng `torPassword` / `torCookieFile` trong cài đặt.
Có thể tắt Tor trong cài đặt hoặc bằng nút **Đổi Tor IP** để đổi circuit thủ công.

## Web UI

- Trạng thái Local IP (ưu tiên / đang chờ 429 kèm đếm ngược), Tor, số proxy sống, thống kê request/429/retry.
- Thêm/xoá proxy, kiểm tra, lọc proxy chết, xem ping và cooldown 429 của từng proxy.
- Quản lý **API key**: tạo, copy, tắt/bật, xoá; cảnh báo khi bắt buộc key nhưng chưa có key hoạt động.
- Cài đặt: yêu cầu API key, cooldown local/proxy, chu kỳ và timeout lọc, số luồng lọc, số lần lỗi để xoá, số lần thử/request,
  Tor, upstream base URL/key, URL kiểm tra.
- Nhật ký sự kiện (429, đổi egress, đổi Tor circuit, proxy chết bị xoá...).

## API key cho client

Router kiểm tra API key do người dùng tạo trong web UI (mục **API key**), mặc định bật (`requireApiKey: true`).

- Tạo key trong web UI → key có dạng `kr-...`; có thể copy, tắt/bật hoặc xoá.
- Client gửi key qua `Authorization: Bearer <key>` hoặc `x-api-key: <key>`.
- Thiếu/sai key trả `401` (định dạng lỗi OpenAI). Key bị tắt cũng bị từ chối.
- Khi bật yêu cầu key và chưa có key hoạt động, mọi request model bị `401` cho tới khi tạo key.
- Router luôn gửi `Authorization: Bearer <upstreamKey>` lên upstream; key của client không bị chuyển tiếp.
- Web UI và `/api/*` không cần key (dùng để quản trị). Tắt yêu cầu key trong cài đặt nếu muốn mở công khai.

## Tool call / function calling

Router chuyển tiếp nguyên gốc body và phản hồi nên tool call đầy đủ: `tools`, `tool_choice`,
`parallel_tool_calls`, tin nhắn `role: tool` / `tool_call_id`, phản hồi `tool_calls` (non-stream) và
delta `tool_calls` từng phần trong SSE (stream), `reasoning_content`... Không thêm/bớt field nào.

## Deploy lên Railway (A-Z)

Đã có sẵn `Dockerfile` (multi-stage, Alpine) và `railway.toml`.

1. Đẩy code lên GitHub.
2. Trên Railway: **New Project → Deploy from GitHub repo** → chọn repo này. Railway tự đọc `railway.toml`,
   build bằng `Dockerfile`, chạy `/app/kiloproxy`, healthcheck `/healthz`, và tự cấp `PORT`.
3. Trong service → **Volumes** → thêm volume mount tại `/data` để giữ proxy/cài đặt/API key sau khi redeploy
   (`DATA_DIR=/data` đã đặt sẵn trong image).
4. (Tùy chọn) **Variables**: `KILO_BASE`, `KILO_KEY`, `TOR_ADDR`, `TOR_CONTROL`, `TOR_PASSWORD`,
   `TOR_COOKIE_FILE`, `CHECK_URL`. Biến nào đặt trong Railway sẽ ghi đè giá trị lưu trong state.
5. Mở domain Railway cấp → vào web UI → tạo **API key** đầu tiên → dùng URL đó làm `baseURL`.

Chạy bằng Docker ở local:

```bash
docker build -t kiloproxy .
docker run -p 3002:8080 -v kiloproxy-data:/data kiloproxy
# mở http://localhost:3002
```

Ghi chú: container không cài Tor. Nếu cần Tor, trỏ `TOR_ADDR`/`TOR_CONTROL` tới một Tor riêng tư
(hoặc deploy kèm sidecar Tor); nếu không dùng Tor thì tắt trong cài đặt web UI.

## Admin API (dùng bởi web UI)

| Method | Path | Mô tả |
| --- | --- | --- |
| GET | `/api/state` | Toàn bộ trạng thái (settings, proxies, apiKeys, local, tor, stats, logs) |
| POST | `/api/keys` | Body `{"name":"..."}` - tạo API key mới |
| DELETE | `/api/keys/{id}` | Xoá API key |
| POST | `/api/keys/{id}/toggle` | Bật/tắt API key |
| POST | `/api/proxies` | Body `{"text":"proxy1\nproxy2"}` - thêm proxy và bắt đầu kiểm tra |
| DELETE | `/api/proxies/{id}` | Xoá một proxy |
| POST | `/api/proxies/clear` | Xoá tất cả proxy |
| POST | `/api/check` | Bắt đầu kiểm tra tất cả proxy |
| POST | `/api/prune` | Xoá các proxy đang đánh dấu chết |
| POST | `/api/settings` | Cập nhật cài đặt (JSON, gộp vào cài đặt hiện tại) |
| POST | `/api/tor/rotate` | Đổi Tor circuit ngay |
| POST | `/api/local/reset` | Bỏ cooldown local IP thủ công |
| GET | `/healthz` | Kiểm tra server còn sống |

## Cấu trúc

```
main.go       entrypoint, cờ dòng lệnh, chạy server
server.go     proxy handler (retry/429/streaming) + admin API
pool.go       state, chọn egress, cooldown 429, thống kê, lưu state
proxy.go      parse proxy, SOCKS4/4a + SOCKS5 dialer, HTTP client theo egress
tor.go        đổi circuit Tor qua control port (AUTHENTICATE + SIGNAL NEWNYM)
checker.go    kiểm tra proxy sống, worker lọc tự động, lệnh `check`
web.go        nhúng web UI
static/       index.html
build.sh      build bin/kiloproxy
start.sh      chạy trên Termux/Linux (dùng binary có sẵn trong dist/)
dist/         binary tĩnh dựng sẵn (Termux arm64/armv7, Linux amd64)
```
