# 外部系统调用设备控制接口

本文说明外部系统如何通过 HTTP 接口调用设备的手动控制步骤，适用于去皮、清零、清除皮重等场景。

## 1. 调用方式

外部系统通过设备执行接口触发协议模板中的 `manual` 步骤。

支持两种路径：

- 按设备 ID：`POST /api/devices/{device_id}/execute`
- 按设备编码：`POST /api/devices/by-code/{device_code}/execute`

请求头：

```http
X-API-Key: <API_KEY>
Content-Type: application/json
```

## 2. 请求体

```json
{
  "step_id": "tare",
  "params": {}
}
```

字段说明：

- `step_id`：要执行的手动步骤 ID
- `params`：步骤参数覆盖项，通常可留空对象

## 3. 常见手动步骤

梅特勒托利多 MT-SICS 模板中，常见步骤如下：

- `tare`：去皮
- `tare_clear`：清除皮重
- `zero`：归零

其中：

- `tare` 通常对应 `T`
- `tare_clear` 通常对应 `TAC`
- `zero` 通常对应 `Z`

## 4. 示例

### 4.1 去皮

```bash
curl -X POST "http://127.0.0.1:8000/api/devices/12/execute" \
  -H "X-API-Key: quantix-dev-key" \
  -H "Content-Type: application/json" \
  -d '{
    "step_id": "tare",
    "params": {}
  }'
```

### 4.2 清除皮重

```bash
curl -X POST "http://127.0.0.1:8000/api/devices/12/execute" \
  -H "X-API-Key: quantix-dev-key" \
  -H "Content-Type: application/json" \
  -d '{
    "step_id": "tare_clear",
    "params": {}
  }'
```

### 4.3 归零

```bash
curl -X POST "http://127.0.0.1:8000/api/devices/12/execute" \
  -H "X-API-Key: quantix-dev-key" \
  -H "Content-Type: application/json" \
  -d '{
    "step_id": "zero",
    "params": {}
  }'
```

按设备编码调用时，只需要把路径中的 `12` 换成设备编码即可：

```http
POST /api/devices/by-code/MT001/execute
```

## 5. 返回值

成功时返回执行结果，包含：

- `step_id`
- `result`
- `output`

其中 `output` 会包含协议模板的输出内容，如重量、单位、稳定状态、原始报文等。

## 6. 注意事项

- 只允许执行协议模板中 `trigger: "manual"` 的步骤
- 设备必须处于启用状态
- 如果 `step_id` 不存在或不是手动步骤，接口会返回错误
- 对于 MT-SICS 模板，`TAC` 是清除皮重，不等同于普通去皮 `T`

