FROM python:3.14.10-alpine@sha256:0d239dfb0c2f8baf78e6b8276b9eb43e9b43dd8619d634c72e3d17b63ef4bf14
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY app.py .
CMD ["python", "app.py"]
