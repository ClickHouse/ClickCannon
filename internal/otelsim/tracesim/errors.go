package tracesim

import (
	"strconv"
	"strings"

	"clickcannon/internal/otelsim/kv"
	"clickcannon/internal/otelsim/rnd"
	"clickcannon/internal/otelsim/world"
)

// exc is an exception as one service's telemetry reports it: on a span, in an
// error log and in an exception event. Every exception a run can report is
// built once, when the generator is made.
type exc struct {
	typ string
	msg string
	// frames are the stack frames, innermost first. Nil when the language
	// reports no stack trace (Go).
	frames []string
	// attrs are exception.type, exception.message and, when there is a stack
	// trace, exception.stacktrace.
	attrs kv.Set
}

// newExc makes an exception of a service written in lang, optionally caused
// by another.
func newExc(lang, typ, msg string, frames []string, cause *exc) *exc {
	e := &exc{typ: typ, msg: msg, frames: frames}
	e.attrs = kv.Set{{Key: "exception.type", Value: typ}, {Key: "exception.message", Value: msg}}
	if st := formatStack(lang, e, cause); st != "" {
		e.attrs = append(e.attrs, kv.KV{Key: "exception.stacktrace", Value: st})
	}
	return e
}

// formatStack renders a stack trace the way the language's runtime prints it.
func formatStack(lang string, e, cause *exc) string {
	if len(e.frames) == 0 {
		return ""
	}
	var b strings.Builder
	switch lang {
	case "java":
		b.WriteString(e.typ + ": " + e.msg + "\n")
		for _, f := range e.frames {
			b.WriteString("\tat " + f + "\n")
		}
		if cause != nil {
			b.WriteString("Caused by: " + cause.typ + ": " + cause.msg + "\n")
			for _, f := range cause.frames {
				b.WriteString("\tat " + f + "\n")
			}
			if n := len(e.frames) - 1; n > 0 {
				b.WriteString("\t... " + strconv.Itoa(n) + " more\n")
			}
		}
	case "dotnet":
		b.WriteString(e.typ + ": " + e.msg + "\n")
		if cause != nil {
			b.WriteString(" ---> " + cause.typ + ": " + cause.msg + "\n")
			for _, f := range cause.frames {
				b.WriteString("   at " + f + "\n")
			}
			b.WriteString("   --- End of inner exception stack trace ---\n")
		}
		for _, f := range e.frames {
			b.WriteString("   at " + f + "\n")
		}
	case "python":
		// Python prints the outermost frame first and the cause before the
		// exception it led to.
		if cause != nil {
			b.WriteString("Traceback (most recent call last):\n")
			for i := len(cause.frames) - 1; i >= 0; i-- {
				b.WriteString("  " + cause.frames[i] + "\n")
			}
			b.WriteString(cause.typ + ": " + cause.msg + "\n")
			b.WriteString("\nThe above exception was the direct cause of the following exception:\n\n")
		}
		b.WriteString("Traceback (most recent call last):\n")
		for i := len(e.frames) - 1; i >= 0; i-- {
			b.WriteString("  " + e.frames[i] + "\n")
		}
		b.WriteString(e.typ + ": " + e.msg + "\n")
	case "nodejs":
		b.WriteString(e.typ + ": " + e.msg + "\n")
		for _, f := range e.frames {
			b.WriteString("    at " + f + "\n")
		}
	default:
		return ""
	}
	return strings.TrimRight(b.String(), "\n")
}

// lib is how a client library fails: the exception it raises and the frames
// inside it.
type lib struct {
	typ    string
	frames []string
}

// py is one frame of a Python traceback inside an installed package.
func py(file string, line int, fn, code string) string {
	return "File \"/usr/local/lib/python3.12/site-packages/" + file + "\", line " + strconv.Itoa(line) + ", in " + fn + "\n    " + code
}

// libs are the client libraries of each language, by what they talk to: a
// db.system.name, "http", "grpc", a messaging.system.name, "gen_ai.<provider>",
// with "db", "messaging" and "gen_ai" as the fallbacks.
var libs = map[string]map[string]lib{
	"java": {
		"postgresql": {"org.postgresql.util.PSQLException", []string{
			"org.postgresql.core.v3.QueryExecutorImpl.receiveErrorResponse(QueryExecutorImpl.java:2733)",
			"org.postgresql.core.v3.QueryExecutorImpl.processResults(QueryExecutorImpl.java:2420)",
			"org.postgresql.core.v3.QueryExecutorImpl.execute(QueryExecutorImpl.java:372)",
			"org.postgresql.jdbc.PgStatement.executeInternal(PgStatement.java:517)",
			"org.postgresql.jdbc.PgPreparedStatement.executeWithFlags(PgPreparedStatement.java:194)",
			"com.zaxxer.hikari.pool.ProxyPreparedStatement.executeQuery(ProxyPreparedStatement.java:52)",
		}},
		"mysql": {"com.mysql.cj.jdbc.exceptions.MySQLTransactionRollbackException", []string{
			"com.mysql.cj.jdbc.exceptions.SQLError.createSQLException(SQLError.java:115)",
			"com.mysql.cj.jdbc.exceptions.SQLExceptionsMapping.translateException(SQLExceptionsMapping.java:122)",
			"com.mysql.cj.jdbc.ClientPreparedStatement.executeInternal(ClientPreparedStatement.java:912)",
			"com.mysql.cj.jdbc.ClientPreparedStatement.executeUpdateInternal(ClientPreparedStatement.java:1054)",
			"com.zaxxer.hikari.pool.ProxyPreparedStatement.executeUpdate(ProxyPreparedStatement.java:61)",
		}},
		"microsoft.sql_server": {"com.microsoft.sqlserver.jdbc.SQLServerException", []string{
			"com.microsoft.sqlserver.jdbc.SQLServerException.makeFromDatabaseError(SQLServerException.java:276)",
			"com.microsoft.sqlserver.jdbc.SQLServerStatement.getNextResult(SQLServerStatement.java:1787)",
			"com.microsoft.sqlserver.jdbc.SQLServerPreparedStatement.doExecutePreparedStatement(SQLServerPreparedStatement.java:688)",
			"com.microsoft.sqlserver.jdbc.SQLServerPreparedStatement$PrepStmtExecCmd.doExecute(SQLServerPreparedStatement.java:607)",
			"com.zaxxer.hikari.pool.ProxyPreparedStatement.executeQuery(ProxyPreparedStatement.java:52)",
		}},
		"oracle.db": {"java.sql.SQLTransactionRollbackException", []string{
			"oracle.jdbc.driver.T4CTTIoer11.processError(T4CTTIoer11.java:702)",
			"oracle.jdbc.driver.T4CTTIoer11.processError(T4CTTIoer11.java:608)",
			"oracle.jdbc.driver.T4C8Oall.processError(T4C8Oall.java:1335)",
			"oracle.jdbc.driver.T4CPreparedStatement.doOall8(T4CPreparedStatement.java:299)",
			"oracle.jdbc.driver.OraclePreparedStatement.executeInternal(OraclePreparedStatement.java:3888)",
			"com.zaxxer.hikari.pool.ProxyPreparedStatement.execute(ProxyPreparedStatement.java:44)",
		}},
		"mongodb": {"com.mongodb.MongoCommandException", []string{
			"com.mongodb.internal.connection.ProtocolHelper.getCommandFailureException(ProtocolHelper.java:210)",
			"com.mongodb.internal.connection.InternalStreamConnection.receiveCommandMessageResponse(InternalStreamConnection.java:520)",
			"com.mongodb.internal.connection.InternalStreamConnection.sendAndReceive(InternalStreamConnection.java:448)",
			"com.mongodb.client.internal.MongoCollectionImpl.executeSingleWriteRequest(MongoCollectionImpl.java:1096)",
		}},
		"redis": {"io.lettuce.core.RedisLoadingException", []string{
			"io.lettuce.core.internal.ExceptionFactory.createExecutionException(ExceptionFactory.java:139)",
			"io.lettuce.core.protocol.AsyncCommand.completeResult(AsyncCommand.java:120)",
			"io.lettuce.core.protocol.CommandHandler.complete(CommandHandler.java:749)",
			"io.lettuce.core.protocol.CommandHandler.decode(CommandHandler.java:684)",
			"io.netty.channel.AbstractChannelHandlerContext.invokeChannelRead(AbstractChannelHandlerContext.java:442)",
		}},
		"elasticsearch": {"org.elasticsearch.client.ResponseException", []string{
			"org.elasticsearch.client.RestClient.convertResponse(RestClient.java:351)",
			"org.elasticsearch.client.RestClient.performRequest(RestClient.java:317)",
			"org.elasticsearch.client.RestClient.performRequest(RestClient.java:292)",
			"co.elastic.clients.transport.rest_client.RestClientHttpClient.performRequest(RestClientHttpClient.java:91)",
			"co.elastic.clients.transport.ElasticsearchTransportBase.performRequest(ElasticsearchTransportBase.java:144)",
			"co.elastic.clients.elasticsearch.ElasticsearchClient.search(ElasticsearchClient.java:5374)",
		}},
		"db": {"java.sql.SQLException", []string{
			"com.zaxxer.hikari.pool.ProxyPreparedStatement.execute(ProxyPreparedStatement.java:44)",
			"com.zaxxer.hikari.pool.HikariProxyPreparedStatement.execute(HikariProxyPreparedStatement.java)",
		}},
		"http": {"org.springframework.web.client.HttpServerErrorException", []string{
			"org.springframework.web.client.HttpServerErrorException.create(HttpServerErrorException.java:102)",
			"org.springframework.web.client.StatusHandler.lambda$defaultHandler$3(StatusHandler.java:89)",
			"org.springframework.web.client.DefaultRestClient$DefaultResponseSpec.applyStatusHandlers(DefaultRestClient.java:826)",
			"org.springframework.web.client.DefaultRestClient$DefaultResponseSpec.body(DefaultRestClient.java:762)",
		}},
		"grpc": {"io.grpc.StatusRuntimeException", []string{
			"io.grpc.stub.ClientCalls.toStatusRuntimeException(ClientCalls.java:268)",
			"io.grpc.stub.ClientCalls.getUnchecked(ClientCalls.java:249)",
			"io.grpc.stub.ClientCalls.blockingUnaryCall(ClientCalls.java:167)",
		}},
		"kafka": {"org.apache.kafka.common.errors.NotEnoughReplicasException", []string{
			"org.apache.kafka.clients.producer.internals.FutureRecordMetadata.valueOrError(FutureRecordMetadata.java:101)",
			"org.apache.kafka.clients.producer.internals.FutureRecordMetadata.get(FutureRecordMetadata.java:68)",
			"org.springframework.kafka.core.KafkaTemplate.doSend(KafkaTemplate.java:804)",
			"org.springframework.kafka.core.KafkaTemplate.send(KafkaTemplate.java:580)",
		}},
		"rabbitmq": {"com.rabbitmq.client.AlreadyClosedException", []string{
			"com.rabbitmq.client.impl.AMQChannel.ensureIsOpen(AMQChannel.java:258)",
			"com.rabbitmq.client.impl.AMQChannel.transmit(AMQChannel.java:427)",
			"com.rabbitmq.client.impl.ChannelN.basicPublish(ChannelN.java:710)",
			"org.springframework.amqp.rabbit.core.RabbitTemplate.doSend(RabbitTemplate.java:2423)",
		}},
		"messaging": {"jakarta.jms.JMSException", []string{
			"org.springframework.jms.core.JmsTemplate.doSend(JmsTemplate.java:660)",
			"org.springframework.jms.core.JmsTemplate.send(JmsTemplate.java:584)",
		}},
		"gen_ai": {"com.openai.errors.RateLimitException", []string{
			"com.openai.core.handlers.ErrorHandler$withErrorHandler$1.handle(ErrorHandler.kt:68)",
			"com.openai.services.blocking.chat.ChatCompletionServiceImpl$WithRawResponseImpl.create(ChatCompletionServiceImpl.kt:203)",
			"com.openai.services.blocking.chat.ChatCompletionServiceImpl.create(ChatCompletionServiceImpl.kt:60)",
		}},
		"gen_ai.anthropic": {"com.anthropic.errors.InternalServerException", []string{
			"com.anthropic.core.handlers.ErrorHandler$withErrorHandler$1.handle(ErrorHandler.kt:64)",
			"com.anthropic.services.blocking.MessageServiceImpl$WithRawResponseImpl.create(MessageServiceImpl.kt:118)",
			"com.anthropic.services.blocking.MessageServiceImpl.create(MessageServiceImpl.kt:52)",
		}},
	},
	"dotnet": {
		"postgresql": {"Npgsql.PostgresException", []string{
			"Npgsql.Internal.NpgsqlConnector.ReadMessageLong(Boolean async, DataRowLoadingMode dataRowLoadingMode, Boolean readingNotifications, Boolean isReadingPrependedMessage)",
			"Npgsql.NpgsqlDataReader.NextResult(Boolean async, Boolean isConsuming, CancellationToken cancellationToken)",
			"Npgsql.NpgsqlCommand.ExecuteReader(Boolean async, CommandBehavior behavior, CancellationToken cancellationToken)",
		}},
		"mysql": {"MySqlConnector.MySqlException", []string{
			"MySqlConnector.Core.ServerSession.ReceiveReplyAsync(IOBehavior ioBehavior, CancellationToken cancellationToken) in /_/src/MySqlConnector/Core/ServerSession.cs:line 894",
			"MySqlConnector.Core.ResultSet.ReadResultSetHeaderAsync(IOBehavior ioBehavior) in /_/src/MySqlConnector/Core/ResultSet.cs:line 37",
			"MySqlConnector.MySqlDataReader.ActivateResultSet(CancellationToken cancellationToken) in /_/src/MySqlConnector/MySqlDataReader.cs:line 130",
		}},
		"microsoft.sql_server": {"Microsoft.Data.SqlClient.SqlException", []string{
			"Microsoft.Data.SqlClient.SqlConnection.OnError(SqlException exception, Boolean breakConnection, Action`1 wrapCloseInAction)",
			"Microsoft.Data.SqlClient.TdsParser.ThrowExceptionAndWarning(TdsParserStateObject stateObj, SqlCommand command, Boolean callerHasConnectionLock, Boolean asyncClose)",
			"Microsoft.Data.SqlClient.TdsParser.TryRun(RunBehavior runBehavior, SqlCommand cmdHandler, SqlDataReader dataStream, BulkCopySimpleResultSet bulkCopyHandler, TdsParserStateObject stateObj, Boolean& dataReady)",
			"Microsoft.Data.SqlClient.SqlDataReader.TryConsumeMetaData()",
			"Microsoft.Data.SqlClient.SqlCommand.ExecuteReaderAsync(CommandBehavior behavior, CancellationToken cancellationToken)",
		}},
		"oracle.db": {"Oracle.ManagedDataAccess.Client.OracleException", []string{
			"Oracle.ManagedDataAccess.Client.OracleCommand.ExecuteReader(Boolean requery, Boolean fillRequest, CommandBehavior behavior)",
			"Oracle.ManagedDataAccess.Client.OracleCommand.ExecuteDbDataReaderAsync(CommandBehavior behavior, CancellationToken cancellationToken)",
		}},
		"mongodb": {"MongoDB.Driver.MongoCommandException", []string{
			"MongoDB.Driver.Core.WireProtocol.CommandUsingCommandMessageWireProtocol`1.ProcessResponse(ConnectionId connectionId, CommandMessage responseMessage)",
			"MongoDB.Driver.Core.WireProtocol.CommandUsingCommandMessageWireProtocol`1.ExecuteAsync(IConnection connection, CancellationToken cancellationToken)",
			"MongoDB.Driver.Core.Operations.RetryableWriteOperationExecutor.ExecuteAsync[TResult](IRetryableWriteOperation`1 operation, RetryableWriteContext context, CancellationToken cancellationToken)",
		}},
		"redis": {"StackExchange.Redis.RedisServerException", []string{
			"StackExchange.Redis.ConnectionMultiplexer.ExecuteAsyncImpl[T](Message message, ResultProcessor`1 processor, Object state, ServerEndPoint server, T defaultValue) in /_/src/StackExchange.Redis/ConnectionMultiplexer.cs:line 2099",
			"StackExchange.Redis.RedisBase.ExecuteAsync[T](Message message, ResultProcessor`1 processor, ServerEndPoint server, T defaultValue) in /_/src/StackExchange.Redis/RedisBase.cs:line 54",
		}},
		"elasticsearch": {"Elastic.Transport.TransportException", []string{
			"Elastic.Transport.DistributedTransport`1.HandleTransportException(BoundConfiguration boundConfiguration, Exception clientException, Exception seenException, Endpoint endpoint, TResponse response, RequestPipeline pipeline)",
			"Elastic.Transport.DistributedTransport`1.RequestCoreAsync[TResponse](Boolean isAsync, EndpointPath path, PostData data, Action`1 configureActivity, IRequestConfiguration localConfiguration, CancellationToken cancellationToken)",
			"Elastic.Clients.Elasticsearch.ElasticsearchClient.DoRequestCoreAsync[TRequest,TResponse,TRequestParameters](Boolean isAsync, TRequest request, Action`1 forceConfiguration, CancellationToken cancellationToken)",
		}},
		"db": {"System.Data.Common.DbException", []string{
			"Microsoft.EntityFrameworkCore.Storage.RelationalCommand.ExecuteReaderAsync(RelationalCommandParameterObject parameterObject, CancellationToken cancellationToken)",
		}},
		"http": {"System.Net.Http.HttpRequestException", []string{
			"System.Net.Http.HttpResponseMessage.EnsureSuccessStatusCode()",
		}},
		"grpc": {"Grpc.Core.RpcException", []string{
			"Grpc.Net.Client.Internal.HttpClientCallInvoker.BlockingUnaryCall[TRequest,TResponse](Method`2 method, String host, CallOptions options, TRequest request)",
			"Grpc.Core.Interceptors.InterceptingCallInvoker.<BlockingUnaryCall>b__3_0[TRequest,TResponse](TRequest req, ClientInterceptorContext`2 ctx)",
			"Grpc.Core.ClientBase.ClientBaseConfiguration.ClientBaseConfigurationInterceptor.BlockingUnaryCall[TRequest,TResponse](TRequest request, ClientInterceptorContext`2 context, BlockingUnaryCallContinuation`2 continuation)",
		}},
		"kafka": {"Confluent.Kafka.ProduceException`2", []string{
			"Confluent.Kafka.Producer`2.ProduceAsync(TopicPartition topicPartition, Message`2 message, CancellationToken cancellationToken)",
		}},
		"rabbitmq": {"RabbitMQ.Client.Exceptions.AlreadyClosedException", []string{
			"RabbitMQ.Client.Impl.SessionBase.Transmit[T](T& cmd)",
			"RabbitMQ.Client.Impl.ChannelBase.BasicPublishAsync[TProperties](String exchange, String routingKey, Boolean mandatory, TProperties basicProperties, ReadOnlyMemory`1 body, CancellationToken cancellationToken)",
		}},
		"messaging": {"System.InvalidOperationException", []string{
			"MassTransit.Transports.SendEndpoint.Send[T](T message, CancellationToken cancellationToken)",
		}},
		"gen_ai": {"System.ClientModel.ClientResultException", []string{
			"OpenAI.ClientPipelineExtensions.ProcessMessageAsync(ClientPipeline pipeline, PipelineMessage message, RequestOptions options)",
			"OpenAI.Chat.ChatClient.CompleteChatAsync(BinaryContent content, RequestOptions options)",
			"OpenAI.Chat.ChatClient.CompleteChatAsync(IEnumerable`1 messages, ChatCompletionOptions options, CancellationToken cancellationToken)",
		}},
	},
	"python": {
		"postgresql": {"psycopg.errors.SerializationFailure", []string{
			py("psycopg/cursor.py", 97, "execute", "raise ex.with_traceback(None)"),
			py("sqlalchemy/engine/default.py", 951, "do_execute", "cursor.execute(statement, parameters)"),
			py("sqlalchemy/engine/base.py", 1967, "_exec_single_context", "self.dialect.do_execute("),
		}},
		"mysql": {"pymysql.err.OperationalError", []string{
			py("pymysql/err.py", 150, "raise_mysql_exception", "raise errorclass(errno, errval)"),
			py("pymysql/protocol.py", 219, "raise_for_error", "err.raise_mysql_exception(self._data)"),
			py("pymysql/connections.py", 775, "_read_packet", "packet.raise_for_error()"),
			py("pymysql/cursors.py", 153, "execute", "result = self._query(query)"),
		}},
		"microsoft.sql_server": {"pyodbc.Error", []string{
			py("sqlalchemy/engine/default.py", 951, "do_execute", "cursor.execute(statement, parameters)"),
			py("sqlalchemy/engine/base.py", 1967, "_exec_single_context", "self.dialect.do_execute("),
		}},
		"oracle.db": {"oracledb.exceptions.DatabaseError", []string{
			py("oracledb/cursor.py", 708, "execute", "impl.execute(self)"),
			py("sqlalchemy/engine/default.py", 951, "do_execute", "cursor.execute(statement, parameters)"),
		}},
		"mongodb": {"pymongo.errors.OperationFailure", []string{
			py("pymongo/helpers_shared.py", 247, "_check_command_response", "raise OperationFailure(errmsg, code, response, max_wire_version)"),
			py("pymongo/synchronous/network.py", 198, "command", "helpers_shared._check_command_response("),
			py("pymongo/synchronous/pool.py", 414, "command", "return command("),
			py("pymongo/synchronous/collection.py", 2021, "_retryable_non_cursor_read", "return self._database.client._retryable_read(func, self._read_preference_for(s), s, operation)"),
		}},
		"redis": {"redis.exceptions.BusyLoadingError", []string{
			py("redis/connection.py", 644, "read_response", "raise response"),
			py("redis/client.py", 628, "parse_response", "response = connection.read_response()"),
			py("redis/client.py", 605, "_send_command_parse_response", "return self.parse_response(conn, command_name, **options)"),
			py("redis/client.py", 622, "execute_command", "return self._execute_command(*args, **options)"),
		}},
		"elasticsearch": {"elasticsearch.ApiError", []string{
			py("elasticsearch/_sync/client/_base.py", 352, "_perform_request", "raise HTTP_EXCEPTIONS.get(meta.status, ApiError)("),
			py("elasticsearch/_sync/client/_base.py", 271, "perform_request", "response = self._perform_request("),
			py("elasticsearch/_sync/client/__init__.py", 4119, "search", "return self.perform_request(  # type: ignore[return-value]"),
		}},
		"db": {"sqlalchemy.exc.OperationalError", []string{
			py("sqlalchemy/engine/base.py", 1967, "_exec_single_context", "self.dialect.do_execute("),
			py("sqlalchemy/engine/base.py", 1846, "_execute_context", "return self._exec_single_context("),
		}},
		"http": {"requests.exceptions.HTTPError", []string{
			py("requests/models.py", 1026, "raise_for_status", "raise HTTPError(http_error_msg, response=self)"),
		}},
		"grpc": {"grpc._channel._InactiveRpcError", []string{
			py("grpc/_channel.py", 1006, "_end_unary_response_blocking", "raise _InactiveRpcError(state)  # pytype: disable=not-instantiable"),
			py("grpc/_channel.py", 1181, "__call__", "return _end_unary_response_blocking(state, call, False, None)"),
			py("grpc/_interceptor.py", 277, "__call__", "response, ignored_call = self._with_call("),
		}},
		"kafka": {"cimpl.KafkaException", []string{
			py("opentelemetry/instrumentation/confluent_kafka/__init__.py", 162, "flush", "return self._producer.flush(timeout)"),
		}},
		"rabbitmq": {"pika.exceptions.ConnectionClosedByBroker", []string{
			py("pika/adapters/blocking_connection.py", 1343, "_flush_output", "raise self._closing_reason  # pylint: disable=E0702"),
			py("pika/adapters/blocking_connection.py", 2259, "basic_publish", "self._flush_output()"),
		}},
		"messaging": {"kombu.exceptions.OperationalError", []string{
			py("kombu/connection.py", 472, "_reraise_as_library_errors", "raise ConnectionError(str(exc)) from exc"),
		}},
		"gen_ai": {"openai.RateLimitError", []string{
			py("openai/_base_client.py", 1047, "request", "raise self._make_status_error_from_response(err.response) from None"),
			py("openai/_base_client.py", 1259, "post", "return cast(ResponseT, self.request(cast_to, opts, stream=stream, stream_cls=stream_cls))"),
			py("openai/resources/embeddings.py", 132, "create", "return self._post("),
		}},
		"gen_ai.anthropic": {"anthropic.InternalServerError", []string{
			py("anthropic/_base_client.py", 1059, "request", "raise self._make_status_error_from_response(err.response) from None"),
			py("anthropic/_base_client.py", 1324, "post", "return cast(ResponseT, self.request(cast_to, opts, stream=stream, stream_cls=stream_cls))"),
			py("anthropic/resources/messages/messages.py", 978, "create", "return self._post("),
		}},
	},
	"nodejs": {
		"postgresql": {"DatabaseError", []string{
			"Parser.parseErrorMessage (/app/node_modules/pg-protocol/dist/parser.js:285:98)",
			"Parser.handlePacket (/app/node_modules/pg-protocol/dist/parser.js:122:29)",
			"Parser.parse (/app/node_modules/pg-protocol/dist/parser.js:35:38)",
			"Socket.<anonymous> (/app/node_modules/pg-protocol/dist/index.js:11:42)",
		}},
		"mysql": {"Error", []string{
			"Packet.asError (/app/node_modules/mysql2/lib/packets/packet.js:740:17)",
			"Execute.execute (/app/node_modules/mysql2/lib/commands/command.js:29:26)",
			"PoolConnection.handlePacket (/app/node_modules/mysql2/lib/base/connection.js:475:34)",
			"PacketParser.onPacket (/app/node_modules/mysql2/lib/base/connection.js:93:12)",
		}},
		"microsoft.sql_server": {"RequestError", []string{
			"handleError (/app/node_modules/mssql/lib/tedious/request.js:384:15)",
			"Connection.emit (node:events:518:28)",
			"Connection.emit (/app/node_modules/tedious/lib/connection.js:970:18)",
		}},
		"oracle.db": {"Error", []string{
			"Object.throwErr (/app/node_modules/oracledb/lib/errors.js:824:10)",
			"Connection.execute (/app/node_modules/oracledb/lib/connection.js:1069:20)",
		}},
		"mongodb": {"MongoServerError", []string{
			"Connection.sendCommand (/app/node_modules/mongodb/lib/cmap/connection.js:299:27)",
			"process.processTicksAndRejections (node:internal/process/task_queues:105:5)",
			"async Connection.command (/app/node_modules/mongodb/lib/cmap/connection.js:327:26)",
			"async Server.command (/app/node_modules/mongodb/lib/sdam/server.js:168:29)",
		}},
		"redis": {"ReplyError", []string{
			"parseError (/app/node_modules/redis-parser/lib/parser.js:179:12)",
			"parseType (/app/node_modules/redis-parser/lib/parser.js:302:14)",
		}},
		"elasticsearch": {"ResponseError", []string{
			"SniffingTransport._request (/app/node_modules/@elastic/transport/lib/Transport.js:543:27)",
			"process.processTicksAndRejections (node:internal/process/task_queues:105:5)",
			"async Client.SearchApi [as search] (/app/node_modules/@elastic/elasticsearch/lib/api/api/search.js:72:12)",
		}},
		"db": {"Error", []string{
			"Client_PG._query (/app/node_modules/knex/lib/dialects/postgres/index.js:283:26)",
		}},
		"http": {"AxiosError", []string{
			"settle (/app/node_modules/axios/dist/node/axios.cjs:2053:12)",
			"IncomingMessage.handleStreamEnd (/app/node_modules/axios/dist/node/axios.cjs:3170:11)",
			"IncomingMessage.emit (node:events:530:35)",
			"endReadableNT (node:internal/streams/readable:1698:12)",
			"Axios.request (/app/node_modules/axios/dist/node/axios.cjs:4317:41)",
		}},
		"grpc": {"Error", []string{
			"callErrorFromStatus (/app/node_modules/@grpc/grpc-js/build/src/call.js:32:19)",
			"Object.onReceiveStatus (/app/node_modules/@grpc/grpc-js/build/src/client.js:193:76)",
			"Object.onReceiveStatus (/app/node_modules/@grpc/grpc-js/build/src/client-interceptors.js:361:141)",
		}},
		"kafka": {"KafkaJSProtocolError", []string{
			"createErrorFromCode (/app/node_modules/kafkajs/src/protocol/error.js:581:10)",
			"Object.parse (/app/node_modules/kafkajs/src/protocol/requests/produce/v3/response.js:47:11)",
			"Connection.send (/app/node_modules/kafkajs/src/network/connection.js:433:35)",
		}},
		"rabbitmq": {"IllegalOperationError", []string{
			"ConfirmChannel.<anonymous> (/app/node_modules/amqplib/lib/channel.js:159:11)",
			"ConfirmChannel.publish (/app/node_modules/amqplib/lib/channel_model.js:303:17)",
		}},
		"messaging": {"Error", []string{
			"process.processTicksAndRejections (node:internal/process/task_queues:105:5)",
		}},
		"gen_ai": {"RateLimitError", []string{
			"APIError.generate (/app/node_modules/openai/core/error.js:63:20)",
			"OpenAI.makeStatusError (/app/node_modules/openai/client.js:158:32)",
			"OpenAI.makeRequest (/app/node_modules/openai/client.js:301:30)",
		}},
		"gen_ai.anthropic": {"InternalServerError", []string{
			"APIError.generate (/app/node_modules/@anthropic-ai/sdk/core/error.js:66:20)",
			"Anthropic.makeStatusError (/app/node_modules/@anthropic-ai/sdk/client.js:155:32)",
			"Anthropic.makeRequest (/app/node_modules/@anthropic-ai/sdk/client.js:309:30)",
		}},
	},
	// Go reports the error's type and message, and no stack trace.
	"go": {
		"postgresql":           {typ: "*pgconn.PgError"},
		"mysql":                {typ: "*mysql.MySQLError"},
		"microsoft.sql_server": {typ: "mssql.Error"},
		"oracle.db":            {typ: "*network.OracleError"},
		"mongodb":              {typ: "mongo.CommandError"},
		"redis":                {typ: "proto.RedisError"},
		"elasticsearch":        {typ: "*types.ElasticsearchError"},
		"db":                   {typ: "*errors.errorString"},
		"http":                 {typ: "*errors.errorString"},
		"grpc":                 {typ: "*status.Error"},
		"kafka":                {typ: "*kerr.Error"},
		"rabbitmq":             {typ: "*amqp091.Error"},
		"messaging":            {typ: "*errors.errorString"},
		"gen_ai":               {typ: "*openai.Error"},
		"gen_ai.anthropic":     {typ: "*anthropic.Error"},
	},
}

// libFor finds the library a language uses for a kind of call ("db",
// "messaging", "gen_ai", "http", "grpc") to a system.
func libFor(lang, kind, system string) lib {
	m := libs[lang]
	switch kind {
	case "http", "grpc":
		return m[kind]
	case "gen_ai":
		if l, ok := m["gen_ai."+system]; ok {
			return l
		}
		return m["gen_ai"]
	}
	if l, ok := m[system]; ok {
		return l
	}
	return m[kind]
}

// serverFrames are the frames of the framework that calls a handler, by
// language and kind of operation, innermost first. system is the messaging
// system a consumer reads from: the client library that hands it a message
// is not the same for a queue as for a log.
func serverFrames(lang string, kind world.OpKind, system string) []string {
	switch lang {
	case "java":
		switch kind {
		case world.OpHTTP:
			return []string{
				"java.base/jdk.internal.reflect.DirectMethodHandleAccessor.invoke(DirectMethodHandleAccessor.java:103)",
				"java.base/java.lang.reflect.Method.invoke(Method.java:580)",
				"org.springframework.web.method.support.InvocableHandlerMethod.doInvoke(InvocableHandlerMethod.java:258)",
				"org.springframework.web.servlet.mvc.method.annotation.RequestMappingHandlerAdapter.handleInternal(RequestMappingHandlerAdapter.java:804)",
				"org.springframework.web.servlet.DispatcherServlet.doDispatch(DispatcherServlet.java:1089)",
				"org.springframework.web.servlet.FrameworkServlet.service(FrameworkServlet.java:885)",
				"jakarta.servlet.http.HttpServlet.service(HttpServlet.java:658)",
				"org.apache.catalina.core.ApplicationFilterChain.doFilter(ApplicationFilterChain.java:164)",
				"org.apache.catalina.core.StandardWrapperValve.invoke(StandardWrapperValve.java:167)",
				"org.apache.coyote.http11.Http11Processor.service(Http11Processor.java:384)",
				"org.apache.tomcat.util.net.NioEndpoint$SocketProcessor.doRun(NioEndpoint.java:1744)",
				"org.apache.tomcat.util.threads.ThreadPoolExecutor.runWorker(ThreadPoolExecutor.java:1190)",
				"org.apache.tomcat.util.threads.TaskThread$WrappingRunnable.run(TaskThread.java:63)",
				"java.base/java.lang.Thread.run(Thread.java:1583)",
			}
		case world.OpGRPC:
			return []string{
				"io.grpc.stub.ServerCalls$UnaryServerCallHandler$UnaryServerCallListener.onHalfClose(ServerCalls.java:182)",
				"io.grpc.internal.ServerCallImpl$ServerStreamListenerImpl.halfClosed(ServerCallImpl.java:356)",
				"io.grpc.internal.ServerImpl$JumpToApplicationThreadServerStreamListener$1HalfClosed.runInContext(ServerImpl.java:861)",
				"io.grpc.internal.ContextRunnable.run(ContextRunnable.java:37)",
				"io.grpc.internal.SerializingExecutor.run(SerializingExecutor.java:133)",
				"java.base/java.util.concurrent.ThreadPoolExecutor.runWorker(ThreadPoolExecutor.java:1144)",
				"java.base/java.util.concurrent.ThreadPoolExecutor$Worker.run(ThreadPoolExecutor.java:642)",
				"java.base/java.lang.Thread.run(Thread.java:1583)",
			}
		}
		if system == "rabbitmq" {
			return []string{
				"org.springframework.amqp.rabbit.listener.adapter.MessagingMessageListenerAdapter.invokeHandler(MessagingMessageListenerAdapter.java:281)",
				"org.springframework.amqp.rabbit.listener.adapter.MessagingMessageListenerAdapter.onMessage(MessagingMessageListenerAdapter.java:165)",
				"org.springframework.amqp.rabbit.listener.AbstractMessageListenerContainer.doInvokeListener(AbstractMessageListenerContainer.java:1682)",
				"org.springframework.amqp.rabbit.listener.AbstractMessageListenerContainer.executeListener(AbstractMessageListenerContainer.java:1526)",
				"org.springframework.amqp.rabbit.listener.SimpleMessageListenerContainer$AsyncMessageProcessingConsumer.mainLoop(SimpleMessageListenerContainer.java:1444)",
				"org.springframework.amqp.rabbit.listener.SimpleMessageListenerContainer$AsyncMessageProcessingConsumer.run(SimpleMessageListenerContainer.java:1335)",
				"java.base/java.lang.Thread.run(Thread.java:1583)",
			}
		}
		return []string{
			"org.springframework.kafka.listener.KafkaMessageListenerContainer$ListenerConsumer.doInvokeOnMessage(KafkaMessageListenerContainer.java:2800)",
			"org.springframework.kafka.listener.KafkaMessageListenerContainer$ListenerConsumer.invokeRecordListener(KafkaMessageListenerContainer.java:2618)",
			"org.springframework.kafka.listener.KafkaMessageListenerContainer$ListenerConsumer.pollAndInvoke(KafkaMessageListenerContainer.java:1380)",
			"org.springframework.kafka.listener.KafkaMessageListenerContainer$ListenerConsumer.run(KafkaMessageListenerContainer.java:1310)",
			"java.base/java.util.concurrent.CompletableFuture$AsyncRun.run(CompletableFuture.java:1804)",
			"java.base/java.lang.Thread.run(Thread.java:1583)",
		}
	case "dotnet":
		switch kind {
		case world.OpHTTP:
			return []string{
				"Microsoft.AspNetCore.Mvc.Infrastructure.ActionMethodExecutor.TaskOfIActionResultExecutor.Execute(ActionContext actionContext, IActionResultTypeMapper mapper, ObjectMethodExecutor executor, Object controller, Object[] arguments)",
				"Microsoft.AspNetCore.Mvc.Infrastructure.ControllerActionInvoker.<InvokeActionMethodAsync>g__Awaited|12_0(ControllerActionInvoker invoker, ValueTask`1 actionResultValueTask)",
				"Microsoft.AspNetCore.Routing.EndpointMiddleware.<Invoke>g__AwaitRequestTask|7_0(Endpoint endpoint, Task requestTask, ILogger logger)",
				"Microsoft.AspNetCore.Diagnostics.ExceptionHandlerMiddlewareImpl.<Invoke>g__Awaited|10_0(ExceptionHandlerMiddlewareImpl middleware, HttpContext context, Task task)",
			}
		case world.OpGRPC:
			return []string{
				"Grpc.Shared.Server.UnaryServerMethodInvoker`3.ResolvedInterceptorInvoker(TRequest resolvedRequest, ServerCallContext resolvedContext)",
				"Grpc.AspNetCore.Server.Internal.CallHandlers.UnaryServerCallHandler`3.HandleCallAsyncCore(HttpContext httpContext, HttpContextServerCallContext serverCallContext)",
				"Grpc.AspNetCore.Server.Internal.CallHandlers.ServerCallHandlerBase`3.<HandleCallAsync>g__AwaitHandleCall|8_0(HttpContextServerCallContext serverCallContext, Method`2 method, Task handleCall)",
			}
		}
		return []string{
			"Microsoft.Extensions.Hosting.BackgroundService.<>c__DisplayClass4_0.<<StartAsync>b__0>d.MoveNext()",
		}
	case "python":
		switch kind {
		case world.OpHTTP:
			return []string{
				py("fastapi/routing.py", 212, "run_endpoint_function", "return await dependant.call(**values)"),
				py("fastapi/routing.py", 301, "app", "raw_response = await run_endpoint_function("),
				py("starlette/routing.py", 288, "handle", "await self.app(scope, receive, send)"),
				py("starlette/routing.py", 734, "app", "await route.handle(scope, receive, send)"),
				py("starlette/middleware/errors.py", 165, "__call__", "await self.app(scope, receive, _send)"),
				py("fastapi/applications.py", 1054, "__call__", "await super().__call__(scope, receive, send)"),
				py("uvicorn/protocols/http/httptools_impl.py", 409, "run_asgi", "result = await app(  # type: ignore[func-returns-value]"),
			}
		case world.OpGRPC:
			return []string{
				py("grpc/_server.py", 610, "_call_behavior", "response_or_iterator = behavior(argument, context)"),
				py("opentelemetry/instrumentation/grpc/_server.py", 300, "telemetry_interceptor", "return behavior(request_or_iterator, context)"),
			}
		}
		if system == "rabbitmq" {
			// pika calls the consumer's callback from its own event loop.
			return []string{
				py("opentelemetry/instrumentation/pika/utils.py", 73, "decorated_callback", "retval = callback(channel, method, properties, body)"),
				py("pika/adapters/blocking_connection.py", 1510, "_dispatch_events", "consumer_info.on_message_callback(self, evt.method,"),
				py("pika/adapters/blocking_connection.py", 567, "_dispatch_channel_events", "impl_channel._get_cookie()._dispatch_events()"),
				py("pika/adapters/blocking_connection.py", 851, "process_data_events", "self._dispatch_channel_events()"),
				py("pika/adapters/blocking_connection.py", 2044, "_process_data_events", "self.connection.process_data_events(time_limit=time_limit)"),
				py("pika/adapters/blocking_connection.py", 1883, "start_consuming", "self._process_data_events(time_limit=None)"),
			}
		}
		// A Kafka consumer polls in a loop of the service's own and calls
		// its handler itself: no library is on the stack by then.
		return nil
	case "nodejs":
		if kind == world.OpConsumer {
			if system == "rabbitmq" {
				return []string{
					"Channel.BaseChannel.dispatchMessage (/app/node_modules/amqplib/lib/channel.js:483:12)",
					"Channel.BaseChannel.handleDelivery (/app/node_modules/amqplib/lib/channel.js:492:15)",
					"Channel.emit (node:events:518:28)",
					"Channel.content [as handleMessage] (/app/node_modules/amqplib/lib/channel.js:328:9)",
					"Channel.C.acceptMessageFrame (/app/node_modules/amqplib/lib/channel.js:243:31)",
					"Channel.C.accept (/app/node_modules/amqplib/lib/channel.js:396:17)",
					"Connection.mainAccept [as accept] (/app/node_modules/amqplib/lib/connection.js:63:33)",
					"Socket.go (/app/node_modules/amqplib/lib/connection.js:486:48)",
				}
			}
			return []string{
				"Runner.processEachMessage (/app/node_modules/kafkajs/src/consumer/runner.js:231:9)",
				"process.processTicksAndRejections (node:internal/process/task_queues:105:5)",
			}
		}
		return []string{
			"Layer.handle [as handle_request] (/app/node_modules/express/lib/router/layer.js:95:5)",
			"next (/app/node_modules/express/lib/router/route.js:149:13)",
			"Route.dispatch (/app/node_modules/express/lib/router/route.js:119:3)",
			"process.processTicksAndRejections (node:internal/process/task_queues:105:5)",
		}
	}
	return nil
}

// appFrame is one frame in the service's own code. layer is "handler",
// "service" or "client"; class and method are in words ("stock levels",
// "get order") and are put in the language's style.
func (n *names) appFrame(layer, class, method string, kind world.OpKind) string {
	ln := line(n.service, layer, class, method)
	switch n.lang {
	case "java":
		pkg, suffix := "service", "Service"
		switch layer {
		case "handler":
			switch kind {
			case world.OpHTTP:
				pkg, suffix = "web", "Controller"
			case world.OpGRPC:
				pkg, suffix = "grpc", "GrpcService"
			default:
				pkg, suffix = "messaging", "Listener"
			}
		case "client":
			pkg, suffix = clientDir(class, false), ""
		}
		cls := pascal(class) + suffix
		return "com." + n.ns + "." + n.short + "." + pkg + "." + cls + "." + camel(method) + "(" + cls + ".java:" + ln + ")"
	case "dotnet":
		dir, suffix, args := "Services", "Service", "CancellationToken cancellationToken"
		switch layer {
		case "handler":
			switch kind {
			case world.OpHTTP:
				dir, suffix, args = "Controllers", "Controller", "CancellationToken cancellationToken"
			case world.OpGRPC:
				dir, suffix, args = "Grpc", "GrpcService", pascal(method)+"Request request, ServerCallContext context"
			default:
				dir, suffix, args = "Consumers", "Consumer", "ConsumeResult`2 result, CancellationToken cancellationToken"
			}
		case "client":
			dir, suffix = pascal(clientDir(class, true)), ""
		}
		cls := pascal(class) + suffix
		root := n.nsPascal + "." + n.pascal
		return root + "." + dir + "." + cls + "." + pascal(method) + "(" + args + ") in /src/" + root + "/" + dir + "/" + cls + ".cs:line " + ln
	case "python":
		return n.pyFrame(layer, class, method, kind, 0, "")
	case "nodejs":
		dir, suffix := "services", "Service"
		switch layer {
		case "handler":
			dir, suffix = "routes", "Controller"
			if kind == world.OpConsumer {
				dir, suffix = "consumers", "Consumer"
			}
		case "client":
			dir, suffix = clientDir(class, true), ""
		}
		col := strconv.Itoa(5 + int(rnd.Hash(n.service, layer, class, method, "col")%40))
		return "async " + pascal(class) + suffix + "." + camel(method) + " (/app/src/" + dir + "/" + camel(class) + ".js:" + ln + ":" + col + ")"
	}
	return ""
}

// clientDir names the part of a service's code a client class lives in:
// a Java package, or with plural a directory.
func clientDir(class string, plural bool) string {
	switch {
	case strings.HasSuffix(class, " repository"):
		if plural {
			return "repositories"
		}
		return "repository"
	case strings.HasSuffix(class, " publisher"):
		return "messaging"
	}
	if plural {
		return "clients"
	}
	return "client"
}

// pyFrame is one frame of a Python service's own code. offset tells apart the
// lines of one function; code is the line the frame is at, with a default for
// the layer when empty.
func (n *names) pyFrame(layer, class, method string, kind world.OpKind, offset int, code string) string {
	module := "service"
	switch layer {
	case "handler":
		module = "api"
		if code == "" {
			code = "return await service." + snake(method) + "(request)"
		}
		if kind == world.OpConsumer {
			module = "consumer"
			if code == "" || strings.HasPrefix(code, "return await service.") {
				code = "self.service." + snake(method) + "(message)"
			}
		} else if kind == world.OpGRPC {
			module = "servicer"
			if strings.HasPrefix(code, "return await service.") {
				code = "return self.service." + snake(method) + "(request)"
			}
		}
	case "client":
		module = clientDir(class, true) + "/" + snake(class)
		if code == "" {
			code = "return self._client." + snake(method) + "(request)"
		}
	default:
		if code == "" {
			code = "raise RuntimeError(f\"{operation} failed: {reason}\")"
		}
	}
	fn := snake(method)
	if layer == "handler" && kind == world.OpGRPC {
		fn = pascal(method)
	}
	ln := 24 + int(rnd.Hash(n.service, layer, class, method)%310) + offset
	return "File \"/app/" + n.snake + "/" + module + ".py\", line " + strconv.Itoa(ln) + ", in " + fn + "\n    " + code
}

// pyCall is the line of a Python client wrapper that calls into its library.
func pyCall(kind, system, method string) string {
	switch kind {
	case "http":
		return "response.raise_for_status()"
	case "grpc":
		return "return self._stub." + pascal(method) + "(request, timeout=self._timeout)"
	case "gen_ai":
		switch {
		case method == "embed":
			return "response = self._client.embeddings.create(model=self._model, input=texts)"
		case system == "anthropic":
			return "response = self._client.messages.create(**params)"
		}
		return "response = self._client.chat.completions.create(**params)"
	}
	switch system {
	case "mongodb":
		return "return self._collection.find_one(query, session=session)"
	case "redis":
		return "return self._redis.execute_command(*args)"
	case "elasticsearch":
		return "return self._es.search(index=self._index, **query)"
	case "kafka":
		return "self._producer.flush(self._timeout)"
	case "rabbitmq":
		return "self._channel.basic_publish(exchange=self._exchange, routing_key=routing_key, body=body)"
	}
	if kind == "messaging" {
		return "self._producer.publish(message)"
	}
	return "result = self._session.execute(statement, parameters)"
}

// ownFailures are what an operation says when its own code fails.
var ownFailures = []string{
	"unexpected state: precondition failed",
	"request validation failed: missing required field",
	"optimistic lock conflict after 3 attempts",
	"response serialization failed: unexpected null value",
	"too many concurrent requests: bulkhead is full",
	"configuration for the request could not be loaded",
	"invariant violated while assembling the response",
}

// rpcMessage is how a language's gRPC client words a failed call.
func rpcMessage(lang string, f world.Failure) string {
	switch lang {
	case "java":
		return f.Code + ": " + f.Message
	case "dotnet":
		return "Status(StatusCode=\"Internal\", Detail=\"" + f.Message + "\")"
	case "python":
		return "<_InactiveRpcError of RPC that terminated with:\n\tstatus = StatusCode." + f.Code + "\n\tdetails = \"" + f.Message + "\"\n>"
	case "nodejs":
		return "13 " + f.Code + ": " + f.Message
	}
	return "rpc error: code = Internal desc = " + f.Message
}

// httpMessage is how a language's HTTP client words an error response.
func httpMessage(lang string, f world.Failure, method, url string) string {
	switch lang {
	case "java":
		return f.Code + " " + f.Message + ": [no body]"
	case "dotnet":
		return "Response status code does not indicate success: " + f.Code + " (" + f.Message + ")."
	case "python":
		return f.Code + " Server Error: " + f.Message + " for url: " + url
	case "nodejs":
		return "Request failed with status code " + f.Code
	}
	return method + " " + url + ": unexpected status " + f.Code + " " + f.Message
}

// genAIMessage is how a language's SDK words an error from a provider.
func genAIMessage(lang, provider string, f world.Failure) string {
	if lang == "python" {
		switch provider {
		case "anthropic":
			return "Error code: " + f.Code + " - {'type': 'error', 'error': {'type': 'overloaded_error', 'message': '" + f.Message + "'}}"
		case "openai", "azure.ai.openai":
			return "Error code: " + f.Code + " - {'error': {'message': '" + f.Message + "', 'type': 'requests', 'param': None, 'code': 'rate_limit_exceeded'}}"
		}
	}
	if f.Code == "" {
		return f.Message
	}
	return f.Code + " " + f.Message
}
