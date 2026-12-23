use std::io::{Read,Write};
fn main(){let p=std::env::var("PORT").unwrap();let l=std::net::TcpListener::bind(format!("0.0.0.0:{p}")).unwrap();for s in l.incoming(){let mut s=s.unwrap();let mut b=[0;2048];let _=s.read(&mut b);let _=s.write_all(b"HTTP/1.1 200 OK\r\nContent-Length: 10\r\nConnection: close\r\n\r\nhello rust");}}
