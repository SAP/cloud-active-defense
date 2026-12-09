package main

import ( 
  "strconv"
	"errors"
	"encoding/json"
	"bytes"
	"math/rand"
	"strings"

	"sundew/block"
	"sundew/config_parser"
	"sundew/detect"
	"sundew/inject"
	"sundew/shared"
  "sundew/config_proxy"
	"sundew/alert"

	"github.com/tetratelabs/proxy-wasm-go-sdk/proxywasm"
	"github.com/tetratelabs/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/valyala/fastjson"
)

// plugin tick period, config is reread every tick
const tickMilliseconds uint32 = 1000
const maxBodyBytes = 1 * 1024 * 1024 // 1 MB body size cap
const maxPostponedSize = 256         // max throttled requests queued, drop oldest beyond this
var throttleTickMilliseconds int = 0
var throttleLoop int = 0
var updateBlocklist, updateThrottleList []map[string]string
var blocklist []config_parser.BlocklistType
var throttlelist []config_parser.BlocklistType
var blocked bool = false
var blocklistTick int = 60 // 1 minute
var blocklistLoop = 60
var configTick int = 60 // 1 minute
var configLoop int = 50

func main() {
  proxywasm.SetVMContext(&vmContext{})
}

type vmContext struct {
  types.DefaultVMContext
}

func (*vmContext) NewPluginContext(contextID uint32) types.PluginContext {
  return &pluginContext{ postponed: make([]uint32, 0, 1024), contextID: contextID, config: &config_parser.Config{Config: config_parser.ConfigType{} , Decoys: config_parser.DecoyConfig{ Filters: []config_parser.FilterType{}}}}
}

type pluginContext struct {
  // Embed the default plugin context here,
  // so that we don't need to reimplement all the methods.
  types.DefaultPluginContext
  contextID             uint32
  config           *config_parser.Config
  configChecksum        [32]byte
  callBackConfRequested func(numHeaders, bodySize, numTrailers int)
  postponed []uint32
  conf                  PluginConf
}
type PluginConf struct {
  EnvoyAPIKey   string `json:"ENVOY_API_KEY"`
  Namespace     string `json:"NAMESPACE"`
  Deployment    string `json:"DEPLOYMENT"`
}

func (ctx *pluginContext) OnPluginStart(pluginConfigurationSize int) types.OnPluginStartStatus {
  // load decoy config
  pluginConf, _ := proxywasm.GetPluginConfiguration()
  if err := json.Unmarshal(pluginConf, &ctx.conf); err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"failed to unmarshal plugin configuration: %v\"}", err.Error())
    return types.OnPluginStartStatusFailed
  }
	if ctx.conf.Namespace == "" {
    ctx.conf.Namespace = "default"
  }
  if ctx.conf.Deployment == "" {
    ctx.conf.Deployment = "default"
  }

  if err := proxywasm.SetTickPeriodMilliSeconds(tickMilliseconds); err != nil {
    proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"failed to set tick period: %v\"}", err.Error())
    return types.OnPluginStartStatusFailed
  }
  if config_proxy.Debug { proxywasm.LogWarnf("{\"type\": \"debug\", \"content\": \"set tick period milliseconds: %d\"}", tickMilliseconds) }

  ctx.callBackConfRequested = func(numHeaders, bodySize, numTrailers int) {
    emptyConf := config_parser.EmptyConfig()
    responseBody, err := proxywasm.GetHttpCallResponseBody(0, bodySize)
    if err != nil && err != types.ErrorStatusNotFound {
      proxywasm.LogWarnf("{\"type\": \"system\", \"content\": \"could not read body of config file: %v\"}", err.Error())
    }
    jsonBody := map[string]interface{}{}
    err = json.Unmarshal(responseBody, &jsonBody)
    if err != nil {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not unmarshal json: %v\"}", err.Error())
    }
    var configBody bytes.Buffer
    encoder := json.NewEncoder(&configBody)
    encoder.SetEscapeHTML(false)
    err = encoder.Encode(jsonBody["data"])
    if err != nil {
        proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not marshal json: %v\"}", err.Error())
    }

    data, cas, _ := proxywasm.GetSharedData("oldConfig")
    err, oldConfig := config_parser.ParseString(data)
    if err != nil {
      oldConfig = &emptyConf
    }
    err = proxywasm.SetSharedData("oldConfig", configBody.Bytes(), cas)
    if err != nil && !errors.Is(err, types.ErrorStatusCasMismatch){
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"error setting old config: %s\"}", err.Error())
    }
    err, ctx.config = config_parser.ParseString(configBody.Bytes())
    if err != nil {//&& err != types.ErrorStatusNotFound {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not read config: %s\n continue with old config\"}", err)
      ctx.config = oldConfig
      return
    }
    if ctx.config.Config.BlocklistReload != 0 {
      blocklistTick = ctx.config.Config.BlocklistReload
    }
    if ctx.config.Config.ConfigReload != 0 {
      configTick = ctx.config.Config.ConfigReload
    }
    if (ctx.config == nil) {
      ctx.config = &emptyConf
      return
    }
    if (ctx.config.Decoys.MakeChecksum() != oldConfig.Decoys.MakeChecksum()) {
      proxywasm.LogWarnf("{\"type\": \"system\", \"content\": \"read new config\"}")//%v", *ctx.decoyConfig) 
    }
}
  return types.OnPluginStartStatusOK
}

func (ctx *pluginContext) OnTick() {
  //proxywasm.LogInfof("--- plugin tick, rereading config ---")
  if configLoop < configTick && configTick != 0 {
    configLoop++
  } else {
    configLoop = 0
    requestHeaders := [][2]string{
      {":method", "GET"}, {":authority", "controlpanel-api"}, {":path", "/configmanager/" + ctx.conf.Namespace + "/" + ctx.conf.Deployment}, {"accept", "*/*"},
      {"Content-Type", "application/json"}, {"Authorization", ctx.conf.EnvoyAPIKey},
    }
    if _, err := proxywasm.DispatchHttpCall("controlpanel-api", requestHeaders, nil, nil, 5000, ctx.callBackConfRequested); err != nil {
      proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"dispatch httpcall failed: %v\"}", err)
    }
  }
  // Update blocklist via configmanager
  if len(updateBlocklist) != 0 || len(updateThrottleList) != 0 {
    callBackSetBlocklist := func(numHeaders, bodySize, numTrailers int) {
      responseBody, err := proxywasm.GetHttpCallResponseBody(0, bodySize)
      if err != nil {
        proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not read body when setting blocklist: %v\"}", err)
      }
      var jsonResponse map[string]interface{}
      json.Unmarshal(responseBody, &jsonResponse)
      if jsonResponse["code"] != float64(200) {
        proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"error when setting blocklist: %v\"}", string(responseBody))
      }
    }
    type updateBlockData struct {
      Blocklist []map[string]string `json:"blocklist"`
      Throttlelist  []map[string]string `json:"throttle"`
    }
    payload, err := json.Marshal(updateBlockData{ Blocklist: updateBlocklist, Throttlelist: updateThrottleList })
    if err != nil {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not convert updateBlocklist/updateThrottlelist to json: %v\"}", err)
      return
    }
    requestHeadersBlocklist := [][2]string{
      {":method", "POST"}, {":authority", "controlpanel-api"}, {":path", "/configmanager/blocklist/" + ctx.conf.Namespace + "/" + ctx.conf.Deployment}, {"accept", "*/*"},
      {"Content-Type", "application/json"}, {"Authorization", ctx.conf.EnvoyAPIKey},
    }
    if _, err := proxywasm.DispatchHttpCall("controlpanel-api", requestHeadersBlocklist, payload, nil, 5000, callBackSetBlocklist); err != nil {
      proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"dispatch httpcall failed: %v\"}", err)
    }
    updateBlocklist = []map[string]string{}
    updateThrottleList = []map[string]string{}
  }

  // Add delay if
  if throttleLoop < throttleTickMilliseconds && throttleTickMilliseconds !=0 {
    throttleLoop++
  } else if throttleLoop != 0 {
    throttleTickMilliseconds = 0
    throttleLoop = 0
    httpCtxId, tail := ctx.postponed[0], ctx.postponed[1:]
		err := proxywasm.SetEffectiveContext(httpCtxId)
		err = proxywasm.ResumeHttpResponse()
    if err != nil {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"throttle error: error when setting context and resuming: %s\"}", err)
    }
		ctx.postponed = tail
  }
  //Fetch blocklist every minutes
  if blocklistLoop < blocklistTick{
    blocklistLoop++
  } else {
    blocklistLoop = 0
    callBackGetBlocklist:= func(numHeaders, bodySize, numTrailers int) {
      body, err := proxywasm.GetHttpCallResponseBody(0, bodySize)
      if err != nil {
        proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"%v\"}", err.Error())
      }
      var fjsp = fastjson.Parser{}
      jsonResponse, err := fjsp.Parse(string(body))
      if err != nil {
        proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not parse json: %v\"}", err.Error())
      }
      var blocklistData bytes.Buffer
      var throttleData bytes.Buffer
      blocklistData.WriteString("{\"list\":[")
      throttleData.WriteString("{\"list\":[")
      var blocklistCount = 0
      var throttleCount = 0
      if jsonResponse.Exists("data") {
        for _, blocklist := range jsonResponse.GetArray("data") {
          if (string(blocklist.GetStringBytes("type")) == "blocklist") {
            if blocklistCount >= 1 {
              blocklistData.WriteByte(',')
            }
            blocklistData.Write(blocklist.Get("content").MarshalTo(nil))
            blocklistCount++
          }
          if (string(blocklist.GetStringBytes("type")) == "throttle") {
  if throttleCount >= 1 {
              throttleData.WriteByte(',')
            }
            throttleData.Write(blocklist.Get("content").MarshalTo(nil))
            throttleCount++
          }
        }
      }
      blocklistData.WriteString("]}")
      throttleData.WriteString("]}")
      setSharedDataWithCAS("blocklist", blocklistData.Bytes())
      setSharedDataWithCAS("throttlelist", throttleData.Bytes())
    }
    reqHeadBlocklist := [][2]string{
      {":method", "GET"}, {":authority", "controlpanel-api"}, {":path", "/configmanager/blocklist/" + ctx.conf.Namespace + "/" + ctx.conf.Deployment}, {"accept", "*/*"},
      {"Content-Type", "application/json"}, {"Authorization", ctx.conf.EnvoyAPIKey},
    }
    if _, err := proxywasm.DispatchHttpCall("controlpanel-api", reqHeadBlocklist, nil, nil, 5000, callBackGetBlocklist); err != nil {
      proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"dispatch httpcall failed: %v\"}", err)
    }
  }
}

func (ctx *pluginContext) NewHttpContext(contextID uint32) types.HttpContext {
  var err error
  blocklistjson, _, _ := proxywasm.GetSharedData("blocklist")
  err, blocklist = config_parser.BlocklistJsonToStruct(blocklistjson)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"error when parsing blocklist:%s\"}", err)
  }
  throttlelistjson, _, _ := proxywasm.GetSharedData("throttlelist")
  err, throttlelist = config_parser.BlocklistJsonToStruct(throttlelistjson)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"error when parsing throttlelist:%s\"}", err)
  }
  return &httpContext{pluginCtx: ctx, contextID: contextID, config: ctx.config, cookies: make(map[string]string), headers: make(map[string]string), request:  &shared.HttpRequest{ nil, make(map[string]string), make(map[string]string)}, alerts: []alert.AlertParam{}}
}

type httpContext struct {
  types.DefaultHttpContext
  contextID             uint32
  config                *config_parser.Config
  totalRequestBodySize  int
  totalResponseBodySize int
  cookies               map[string]string
  headers               map[string]string
  body                  string
  request               *shared.HttpRequest
  alerts                []alert.AlertParam
  pluginCtx *pluginContext
}

func (ctx *httpContext) OnHttpRequestHeaders(numHeaders int, endOfStream bool) types.Action {
  if numHeaders > 0 {
    removeContentLengthHeader("request")
    headers, err := proxywasm.GetHttpRequestHeaders()
    if err != nil {
      proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"failed to get request headers: %s\"}", err.Error())
      return types.ActionPause
    }

    err, ctx.request.Headers, ctx.request.Cookies = inject.ExtractRequestHeaders(headers)
    if err != nil {
      proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"failed to extract request headers: %s\"}", err.Error())
      return types.ActionPause
    }


    err, ctx.request = inject.OnHttpRequestHeaders(ctx.request, ctx.config)
    if err != nil {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"error while injecting request headers: %v\"}", err.Error())
    }

    empty := ""               // onHttpRequestBody may not be called. set Body to "" to prevent nil panic
    ctx.request.Body = &empty
    err, alerts := detect.OnHttpRequestHeaders(ctx.request, ctx.config)
    if err != nil {
      proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"failed to detect request headers: %s\"}", err.Error())
      return types.ActionPause
    }
    if len(alerts) != 0 {
      ctx.alerts = append(ctx.alerts, alerts...)
    }

  } else {
    if config_proxy.Debug { proxywasm.LogWarn("{\"type\": \"debug\", \"content\": \"no headers in request\"}") } //debug
  }
  action, _ := block.IsBanned(blocklist, ctx.request.Headers, ctx.request.Cookies, ctx.config.Config.Alert)
  if action != "continue" {
    blocked = true
  } else {
    blocked = false
  }
  if action == "pause" {
    return types.ActionPause
  } else if action == "clone" || action == "exhaust" {
    ctx.request.Headers[":authority"] = action
  }

  for header, value := range ctx.request.Headers {
 
    err := proxywasm.RemoveHttpRequestHeader(header)
    if err != nil {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not remove request header (%s): %s\"}", header, err.Error())
    }
 
    err = proxywasm.AddHttpRequestHeader(header, value)
    if err != nil {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not add request header (%s= %s): %s\"}", header, value, err.Error())
    }
  }
  err := proxywasm.RemoveHttpRequestHeader("Cookie")
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not remove request header (%s): %s\"}", "Cookie", err.Error())
  }
  var sb strings.Builder
  for key, value := range ctx.request.Cookies {
    sb.WriteString(key); sb.WriteByte('='); sb.WriteString(value); sb.WriteByte(';')
    }
  strCookie := sb.String()
  err = proxywasm.AddHttpRequestHeader("Cookie", strCookie)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not add request header (%s= %s): %s\"}", "Cookie", strCookie, err.Error())
  }

  
  return types.ActionContinue
}

func (ctx *httpContext) OnHttpRequestBody(bodySize int, endOfStream bool) types.Action {
  ctx.totalRequestBodySize += bodySize
  if !endOfStream {
    if config_proxy.Debug { proxywasm.LogWarnf("{\"type\": \"debug\", \"content\": \"waiting for body...\"}") } //debug
    // wait for entire body
    return types.ActionPause
  }
  if ctx.totalRequestBodySize > maxBodyBytes {
    proxywasm.LogWarnf("{\"type\": \"system\", \"content\": \"request body exceeds %d bytes, skipping body processing\"}", maxBodyBytes)
    return types.ActionContinue
  }
  if config_proxy.Debug { proxywasm.LogWarnf("{\"type\": \"debug\", \"content\": \"--- onhttprequestbody ---\"}") } //debug

  requestBody, err := proxywasm.GetHttpRequestBody(0, ctx.totalRequestBodySize)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not get httprequestbody: %v\"}", err.Error())
    return types.ActionContinue
  }
  *ctx.request.Body = string(requestBody)

  err, injectedBody := inject.OnHttpRequestBody(ctx.request, []byte(*ctx.request.Body), ctx.config)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not inject in reqBody: %v\"}", err.Error())
  }
  *ctx.request.Body = string(injectedBody)

  err = proxywasm.ReplaceHttpRequestBody(injectedBody)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not replace reqBody: %v\"}", err.Error())
  }

  //proxywasm.LogWarnf("\nRequest body: \n%v", ctx.request.Body) //debug

  if config_proxy.Debug { proxywasm.LogWarnf("{\"type\": \"debug\", \"content\": \"detecting in req body now\"}") } //debug
  err, alerts := detect.OnHttpRequestBody(*ctx.request.Body, ctx.request.Headers, ctx.request.Cookies, ctx.config)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not detect: %v\"}", err.Error())
  }
  if len(alerts) != 0 {
    ctx.alerts = append(ctx.alerts, alerts...)
  }
  if config_proxy.Debug { proxywasm.LogWarn("{\"type\": \"debug\", \"content\": \"detection in reqbody done\"}") } //debug

  return types.ActionContinue
}

func setSharedDataWithCAS(key string, data []byte) {
  for {
    _, cas, _ := proxywasm.GetSharedData(key)
    err := proxywasm.SetSharedData(key, data, cas)
    if err == nil {
      break
    }
  }
}

func removeContentLengthHeader(httpType string) {
  var err error
  if httpType == "request" {
    err = proxywasm.RemoveHttpRequestHeader("content-length");
  } else if httpType == "response" {
    err = proxywasm.RemoveHttpResponseHeader("content-length");
  }
  
  if err != nil {
    proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"%s\"}", err.Error())
  }
}

func (ctx *httpContext) OnHttpResponseHeaders(numHeaders int, endOfStream bool) types.Action {
  removeContentLengthHeader("response")
  if config_proxy.Debug { proxywasm.LogWarn("{\"type\": \"debug\", \"content\": \"calling OnHttpResponseHeaders\"}") } // debug

  headers, err := proxywasm.GetHttpResponseHeaders()
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not get response headers: %v\"}", err.Error())
  }

  /*
  proxywasm.LogWarnf("/nresponse headers:") //debug
  for _, header := range headers {
    proxywasm.LogWarnf("%v: %v", header[0], header[1])
    //err = proxywasm.AddHttpResponseHeader(key, header)
  }
  */

  err, ctx.headers, ctx.cookies = inject.ExtractResponseHeaders(headers)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not extract response headers: %v\"}", err.Error())
  }

  err, alerts := detect.OnHttpResponseHeaders(ctx.request, ctx.headers, ctx.cookies, ctx.config)
  if err != nil {
    proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"failed to detect response headers: %s\"}", err.Error())
    return types.ActionPause
  }

  if len(alerts) != 0 {
    ctx.alerts = append(ctx.alerts, alerts...)
  }
  err, injectHeaders := inject.OnHttpResponseHeaders(ctx.request, ctx.headers, ctx.cookies, ctx.config)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not inject response headers: %v\"}", err.Error())
  }

  // insert injected headers
  if config_proxy.Debug { proxywasm.LogWarnf("{\"type\": \"debug\", \"content\": \"adding injected headers to response\"}") }
  // err = proxywasm.ReplaceHttpResponseHeaders(injectHeaders)
  err = proxywasm.RemoveHttpResponseHeader("Set-Cookie")
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not remove response header (%s): %s\"}", "Set-Cookie", err.Error())
  }
  
  for _, header := range injectHeaders {
    //proxywasm.LogWarnf("%v: %v", header[0], header[1])
    if header[0] != "Set-Cookie" {
      err = proxywasm.RemoveHttpResponseHeader(header[0])
      if err != nil {
        proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not remove response header (%s): %s\"}", header[0], err.Error())
      }
    }

    err = proxywasm.AddHttpResponseHeader(header[0], header[1])
    if err != nil {
      proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not add response header (%s= %s): %s\"}", header[0], header[1], err.Error())
    }
  }
  if config_proxy.Debug { proxywasm.LogWarn("{\"type\": \"debug\", \"content\": \"response header injection done\"}") } // debug

  property := block.IsThrottled(throttlelist, ctx.request.Headers, ctx.request.Cookies, ctx.config.Config.Alert)
  if property != "" {
    if len(ctx.pluginCtx.postponed) >= maxPostponedSize {
      proxywasm.LogWarnf("{\"type\": \"system\", \"content\": \"postponed queue full (%d), dropping oldest throttled request\"}", maxPostponedSize)
      ctx.pluginCtx.postponed = ctx.pluginCtx.postponed[1:]
    }
    ctx.pluginCtx.postponed = append(ctx.pluginCtx.postponed, ctx.contextID)
    splitProperty := strings.Split(property, "-")
    if len(splitProperty) == 2 {
      min, _ := strconv.Atoi(splitProperty[0])
      max, _ := strconv.Atoi(splitProperty[1])
      throttleTickMilliseconds = rand.Intn(max - min + 1) + min
    } else {
      throttleTickMilliseconds, err = strconv.Atoi(property)
      if err != nil {
        proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"could not throttle: %s\"}", err.Error())
        return types.ActionContinue
      }
      // throttleTickMilliseconds = throttle
    }
    return types.ActionPause
  }
  return types.ActionContinue
}

func (ctx *httpContext) OnHttpResponseBody(bodySize int, endOfStream bool) types.Action {
  ctx.totalResponseBodySize += bodySize
  if !endOfStream {
    if config_proxy.Debug { proxywasm.LogWarnf("{\"type\": \"debug\", \"content\": \"waiting for body...\"}") } //debug
    // wait for entire body
    return types.ActionPause
  }
  if ctx.totalResponseBodySize > maxBodyBytes {
    proxywasm.LogWarnf("{\"type\": \"system\", \"content\": \"response body exceeds %d bytes, skipping body processing\"}", maxBodyBytes)
    return types.ActionContinue
  }

  originalBody, err := proxywasm.GetHttpResponseBody(0, ctx.totalResponseBodySize)
  ctx.body = string(originalBody)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"failed to get response body: %v\"}", err)
    return types.ActionContinue
  }
  //proxywasm.LogWarnf("this is the originial body: %v", originalBody) //debug

  err, alerts := detect.OnHttpResponseBody(string(originalBody), ctx.headers, ctx.cookies, ctx.config, ctx.request)
  if err != nil {
    proxywasm.LogCriticalf("{\"type\": \"system\", \"content\": \"failed to detect response body: %s\"}", err.Error())
    return types.ActionPause
  }
  if len(alerts) != 0 {
    ctx.alerts = append(ctx.alerts, alerts...)
  }
  // proxywasm.LogWarnf("this is the original body: \n %s", originalBody)
  err, injectedResponse := inject.OnHttpResponseBody( ctx.request, originalBody, ctx.config)
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"failed to inject decoy: %v\"}", err)
    return types.ActionContinue
  }

  err = proxywasm.ReplaceHttpResponseBody(injectedResponse) 
  if err != nil {
    proxywasm.LogErrorf("{\"type\": \"system\", \"content\": \"failed to inject response with decoy payload: %v\"}", err)
    return types.ActionContinue
  }
  if config_proxy.Debug { proxywasm.LogWarn("{\"type\": \"debug\", \"content\": \"succesfully injected sth\"}") } //debug

  return types.ActionContinue
}

func (ctx *httpContext) OnHttpStreamDone() {
  // if blocked {
  //   return
  // }
  resBody := ctx.body
  reqBody := *ctx.request.Body
  session, username := detect.FindSession(map[string]map[string]string{"header": ctx.request.Headers, "cookie": ctx.request.Cookies, "payload": { "payload": reqBody }}, map[string]map[string]string{ "header": ctx.headers, "cookie": ctx.cookies, "payload": { "payload": resBody }}, ctx.config.Config.Alert)
  for i := 0; i < len(ctx.alerts); i++ {
    ctx.alerts[i].LogParameters["session"] = session
    ctx.alerts[i].LogParameters["username"] = username
    ctx.alerts[i].LogParameters["server"] = ctx.config.Config.Server
    alert.SendAlert(&ctx.alerts[i].Filter, ctx.alerts[i].LogParameters, ctx.request.Headers)
  }
  if len(ctx.alerts) > 0 {
    updateThrottleList, updateBlocklist = alert.SetAlertAction(ctx.alerts, ctx.config.Config, ctx.request.Headers, blocklist, throttlelist)

    updateBlocklistJson, _ := json.Marshal(updateBlocklist)
    updateThrottlelistJson, _ := json.Marshal(updateThrottleList)
    proxywasm.LogWarnf("{\"type\": \"event\", \"content\": {\"action\": %s,\"throttle\": %s}}", updateBlocklistJson, updateThrottlelistJson)

    blocklist = block.EvictAndCap(block.AppendBlocklist(blocklist, updateBlocklist), "blocklist")
    blocklistjson, _ := json.Marshal(blocklist)
    setSharedDataWithCAS("blocklist", []byte("{\"list\":" + string(blocklistjson) + "}"))

    throttlelist = block.EvictAndCap(block.AppendBlocklist(throttlelist, updateThrottleList), "throttlelist")
    throttlelistjson, _ := json.Marshal(throttlelist)
    setSharedDataWithCAS("throttlelist", []byte("{\"list\":" + string(throttlelistjson) + "}"))
  }
}
