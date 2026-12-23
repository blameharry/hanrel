import com.sun.net.httpserver.*;import java.net.*;
public class Main{public static void main(String[] a)throws Exception{var s=HttpServer.create(new InetSocketAddress(Integer.parseInt(System.getenv("PORT"))),0);s.createContext("/",x->{byte[] b="hello java".getBytes();x.sendResponseHeaders(200,b.length);x.getResponseBody().write(b);x.close();});s.start();}}
